package flow

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/gravitl/netmaker/grpc/internal/batch"
	"github.com/gravitl/netmaker/grpc/options"
	"github.com/gravitl/netmaker/servercfg"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

var (
	defaultClient     *GrpcClient
	defaultClientOnce sync.Once
)

type GrpcClient struct {
	serverAddr string
	opts       options.Options

	conn   *grpc.ClientConn
	stream FlowService_StreamFlowsClient

	queue *batch.Queue[*FlowEvent]

	stopCh chan struct{}
	wg     sync.WaitGroup
}

func NewGrpcClient(serverAddr string, optFns ...func(*options.Options)) *GrpcClient {
	opts := options.Defaults()
	for _, fn := range optFns {
		fn(&opts)
	}

	return &GrpcClient{
		serverAddr: serverAddr,
		opts:       opts,
		queue:      batch.NewQueue[*FlowEvent]("flow", opts.BatchSize),
		stopCh:     make(chan struct{}),
	}
}

func Client() *GrpcClient {
	defaultClientOnce.Do(func() {
		defaultClient = NewGrpcClient(
			servercfg.GetGrpcEndpoint(),
			options.WithTLSIf(servercfg.IsGrpcTLSEnabled(), &tls.Config{}),
		)
	})
	return defaultClient
}

func (c *GrpcClient) Start() error {
	if err := c.connect(); err != nil {
		return err
	}

	c.wg.Add(1)
	go c.batchLoop()

	return nil
}

func (c *GrpcClient) Stop() error {
	close(c.stopCh)
	c.wg.Wait()
	c.queue.Report(true)

	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

func (c *GrpcClient) Export(event *FlowEvent) error {
	if c.queue.Push(event) {
		go c.flush()
	}
	return nil
}

func (c *GrpcClient) batchLoop() {
	defer c.wg.Done()

	ticker := time.NewTicker(c.opts.BatchTime)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.flush()
		case <-c.stopCh:
			c.flush()
			return
		}
	}
}

func (c *GrpcClient) flush() {
	c.queue.Flush(func(events []*FlowEvent) error {
		return c.sendWithRetries(&FlowEnvelope{Events: events})
	})
}

func (c *GrpcClient) sendWithRetries(env *FlowEnvelope) error {
	var err error

	for attempt := 1; attempt <= c.opts.RetryCount; attempt++ {
		err = c.sendOnce(env)
		if err == nil {
			return nil
		}

		fmt.Printf("[flow] send attempt %d failed: %v\n", attempt, err)
		time.Sleep(c.opts.RetryBackoff)
	}

	return fmt.Errorf("retry limit exceeded: %w", err)
}

func (c *GrpcClient) sendOnce(env *FlowEnvelope) error {
	if c.stream == nil {
		if err := c.reconnect(); err != nil {
			return err
		}
	}

	if err := c.stream.Send(env); err != nil {
		return c.handleStreamError(err)
	}

	resp, err := c.stream.Recv()
	if err != nil {
		return c.handleStreamError(err)
	}

	if !resp.Success {
		return fmt.Errorf("server rejected: %s", resp.Error)
	}

	return nil
}

func (c *GrpcClient) connect() error {
	conn, err := grpc.NewClient(c.serverAddr, grpc.WithTransportCredentials(c.opts.TLSCreds))
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}

	c.conn = conn

	stream, err := NewFlowServiceClient(conn).StreamFlows(context.Background())
	if err != nil {
		return fmt.Errorf("open stream: %w", err)
	}

	c.stream = stream
	return nil
}

func (c *GrpcClient) reconnect() error {
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.stream = nil
	time.Sleep(c.opts.RetryBackoff)
	return c.connect()
}

func (c *GrpcClient) handleStreamError(err error) error {
	if err == io.EOF {
		if recErr := c.reconnect(); recErr != nil {
			return recErr
		}
		return fmt.Errorf("stream closed: %w", err)
	}

	if st, ok := status.FromError(err); ok {
		return fmt.Errorf("grpc status: %s", st.Message())
	}

	return err
}
