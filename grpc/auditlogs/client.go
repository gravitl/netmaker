package auditlogs

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/gravitl/netmaker/grpc/options"
	"github.com/gravitl/netmaker/servercfg"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

const DefaultAuditBatchTime = 5 * time.Second

// ackTimeout bounds how long a batch may wait for the exporter's response.
const ackTimeout = 10 * time.Second

var (
	defaultClient     *GrpcClient
	defaultClientOnce sync.Once
)

type GrpcClient struct {
	serverAddr string
	opts       options.Options

	ackTimeout time.Duration

	// connMu guards conn, stream and cancel. It is held for a whole
	// send/response exchange, since a stream allows only one at a time.
	connMu sync.Mutex
	conn   *grpc.ClientConn
	stream AuditLogService_StreamAuditLogsClient
	cancel context.CancelFunc

	mu     sync.Mutex
	events []*AuditLogEvent

	batchLoopOnce sync.Once
	flushCh       chan struct{}
	stopCh        chan struct{}
	wg            sync.WaitGroup
}

func NewAuditLogsGrpcClient(serverAddr string, optFns ...func(*options.Options)) *GrpcClient {
	opts := options.Defaults()
	opts.BatchTime = DefaultAuditBatchTime
	for _, fn := range optFns {
		fn(&opts)
	}

	return &GrpcClient{
		serverAddr: serverAddr,
		opts:       opts,
		ackTimeout: ackTimeout,
		flushCh:    make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
}

func Client() *GrpcClient {
	defaultClientOnce.Do(func() {
		defaultClient = NewAuditLogsGrpcClient(
			servercfg.GetGrpcEndpoint(),
			options.WithTLSIf(servercfg.IsGrpcTLSEnabled(), &tls.Config{}),
		)

		// The default client is lazy. It connects only when an export is requested.
		// But it still needs to start a batch loop to flush the events cache.
		defaultClient.ensureBatchLoop()
	})
	return defaultClient
}

func (c *GrpcClient) Start() error {
	c.connMu.Lock()
	err := c.connect()
	c.connMu.Unlock()
	if err != nil {
		return err
	}

	c.ensureBatchLoop()
	return nil
}

func (c *GrpcClient) Stop() error {
	close(c.stopCh)
	c.wg.Wait()

	c.connMu.Lock()
	defer c.connMu.Unlock()
	return c.disconnect()
}

// Export queues an event. It never waits for the network: a full batch only
// wakes the batch loop, which is the one goroutine that sends.
func (c *GrpcClient) Export(event *AuditLogEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.events = append(c.events, event)
	if len(c.events) >= c.opts.BatchSize {
		select {
		case c.flushCh <- struct{}{}:
		default: // a flush is already pending
		}
	}
	return nil
}

func (c *GrpcClient) ensureBatchLoop() {
	c.batchLoopOnce.Do(func() {
		c.wg.Add(1)
		go c.batchLoop()
	})
}

func (c *GrpcClient) batchLoop() {
	defer c.wg.Done()

	ticker := time.NewTicker(c.opts.BatchTime)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.flush()
		case <-c.flushCh:
			c.flush()
		case <-c.stopCh:
			c.flush()
			c.mu.Lock()
			if len(c.events) > 0 {
				fmt.Printf("[auditlogs] stopped with %d undelivered events\n", len(c.events))
			}
			c.mu.Unlock()
			return
		}
	}
}

// flush sends the queued events in batches of at most BatchSize. It gives up at
// the first batch that cannot be delivered and leaves the rest for the next flush.
func (c *GrpcClient) flush() {
	for {
		evs := c.nextBatch()
		if len(evs) == 0 {
			return
		}

		if err := c.sendWithRetries(&AuditLogEnvelope{Events: evs}); err != nil {
			fmt.Println("[auditlogs] permanently dropped batch:", err)
			return
		}
	}
}

// nextBatch removes and returns up to BatchSize events from the queue.
func (c *GrpcClient) nextBatch() []*AuditLogEvent {
	c.mu.Lock()
	defer c.mu.Unlock()

	n := min(len(c.events), max(c.opts.BatchSize, 1))
	evs := c.events[:n:n]
	c.events = c.events[n:]
	if len(c.events) == 0 {
		c.events = nil // let go of the events already sent
	}
	return evs
}

func (c *GrpcClient) sendWithRetries(env *AuditLogEnvelope) error {
	var err error

	for attempt := 1; attempt <= c.opts.RetryCount; attempt++ {
		err = c.sendOnce(env)
		if err == nil {
			return nil
		}

		fmt.Printf("[auditlogs] send attempt %d failed: %v\n", attempt, err)
		time.Sleep(c.opts.RetryBackoff)
	}

	return fmt.Errorf("retry limit exceeded: %w", err)
}

// sendOnce sends one batch and waits for its response, for at most ackTimeout.
// A stream that failed or timed out is discarded, so that a late response is
// never taken for the response to another batch.
func (c *GrpcClient) sendOnce(env *AuditLogEnvelope) error {
	c.connMu.Lock()
	defer c.connMu.Unlock()

	if c.stream == nil {
		time.Sleep(c.opts.RetryBackoff)
		if err := c.connect(); err != nil {
			return err
		}
	}

	// Send and Recv take no deadline of their own, canceling the stream unblocks both.
	timer := time.AfterFunc(c.ackTimeout, c.cancel)
	resp, err := c.exchange(env)
	timedOut := !timer.Stop()
	if err != nil || timedOut {
		_ = c.disconnect()
	}
	if err != nil {
		if timedOut {
			return fmt.Errorf("no response within %s: %w", c.ackTimeout, err)
		}
		return err
	}

	if !resp.Success {
		return fmt.Errorf("server rejected: %s", resp.Error)
	}

	return nil
}

// exchange sends one batch on the current stream and reads its response.
func (c *GrpcClient) exchange(env *AuditLogEnvelope) (*AuditLogResponse, error) {
	if err := c.stream.Send(env); err != nil {
		return nil, streamError(err)
	}

	resp, err := c.stream.Recv()
	if err != nil {
		return nil, streamError(err)
	}
	return resp, nil
}

// connect replaces the current connection, if any, with a new one and opens a
// stream on it. connMu must be held.
func (c *GrpcClient) connect() error {
	_ = c.disconnect()

	conn, err := grpc.NewClient(c.serverAddr, grpc.WithTransportCredentials(c.opts.TLSCreds))
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}

	// The context has to outlive this call, so bound only the opening of the stream.
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(c.ackTimeout, cancel)
	stream, err := NewAuditLogServiceClient(conn).StreamAuditLogs(ctx)
	timer.Stop()
	if err != nil {
		cancel()
		_ = conn.Close()
		return fmt.Errorf("open stream: %w", err)
	}

	c.conn, c.stream, c.cancel = conn, stream, cancel
	return nil
}

// disconnect cancels the stream and closes the connection. The next send opens
// new ones. connMu must be held.
func (c *GrpcClient) disconnect() error {
	if c.conn == nil {
		return nil
	}

	c.cancel()
	err := c.conn.Close()
	c.conn, c.stream, c.cancel = nil, nil, nil
	return err
}

// streamError describes an error returned by the stream.
func streamError(err error) error {
	if err == io.EOF {
		return fmt.Errorf("stream closed: %w", err)
	}

	if st, ok := status.FromError(err); ok {
		return fmt.Errorf("grpc status: %s", st.Message())
	}

	return err
}
