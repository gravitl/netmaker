package auditlogs

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gravitl/netmaker/grpc/options"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// exporter is an audit log server that handles streams with the given function.
type exporter struct {
	UnimplementedAuditLogServiceServer
	handle func(AuditLogService_StreamAuditLogsServer) error
}

func (e exporter) StreamAuditLogs(stream AuditLogService_StreamAuditLogsServer) error {
	return e.handle(stream)
}

func startExporter(t *testing.T, handle func(AuditLogService_StreamAuditLogsServer) error) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	RegisterAuditLogServiceServer(srv, exporter{handle: handle})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func newTestClient(addr string, batchSize int) *GrpcClient {
	c := NewAuditLogsGrpcClient(addr,
		options.WithBatchSize(batchSize),
		options.WithBatchTime(20*time.Millisecond),
		options.WithRetryPolicy(3, 10*time.Millisecond),
	)
	c.ackTimeout = 200 * time.Millisecond
	return c
}

func stopWithin(t *testing.T, c *GrpcClient, limit time.Duration) {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- c.Stop() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(limit):
		t.Fatalf("Stop still blocked after %s", limit)
	}
}

func eventIDs(env *AuditLogEnvelope) (ids []string) {
	for _, e := range env.Events {
		ids = append(ids, e.Id)
	}
	return ids
}

// An exporter that reads batches and never answers must not block Stop.
func TestStopReturnsWhenExporterNeverResponds(t *testing.T) {
	addr := startExporter(t, func(stream AuditLogService_StreamAuditLogsServer) error {
		for {
			if _, err := stream.Recv(); err != nil {
				return err
			}
		}
	})

	c := newTestClient(addr, 10)
	require.NoError(t, c.Start())
	require.NoError(t, c.Export(&AuditLogEvent{Id: "1"}))
	stopWithin(t, c, 5*time.Second)
}

// A stream that stops answering is replaced, and the batch is sent again on the
// new one.
func TestBatchIsResentAfterResponseTimeout(t *testing.T) {
	var streams atomic.Int32
	got := make(chan []string, 10)
	addr := startExporter(t, func(stream AuditLogService_StreamAuditLogsServer) error {
		stalled := streams.Add(1) == 1
		for {
			env, err := stream.Recv()
			if err != nil {
				return err
			}
			if stalled {
				continue
			}
			got <- eventIDs(env)
			if err := stream.Send(&AuditLogResponse{Success: true}); err != nil {
				return err
			}
		}
	})

	c := newTestClient(addr, 10)
	require.NoError(t, c.Start())
	require.NoError(t, c.Export(&AuditLogEvent{Id: "1"}))
	select {
	case ids := <-got:
		assert.Equal(t, []string{"1"}, ids)
	case <-time.After(5 * time.Second):
		t.Fatal("batch was not sent again")
	}
	stopWithin(t, c, 5*time.Second)
	assert.EqualValues(t, 2, streams.Load())
}

// Export may be called from many goroutines, but only one batch at a time may
// wait for a response, and every event arrives once and in batches of BatchSize.
func TestConcurrentExportSendsOneBatchAtATime(t *testing.T) {
	const events, batchSize = 60, 4

	var mu sync.Mutex
	seen := make(map[string]int)
	var overlaps, oversized atomic.Int32
	addr := startExporter(t, func(stream AuditLogService_StreamAuditLogsServer) error {
		envs := make(chan *AuditLogEnvelope, events)
		go func() {
			defer close(envs)
			for {
				env, err := stream.Recv()
				if err != nil {
					return
				}
				envs <- env
			}
		}()
		for env := range envs {
			time.Sleep(5 * time.Millisecond)
			if len(envs) > 0 {
				overlaps.Add(1)
			}
			if len(env.Events) > batchSize {
				oversized.Add(1)
			}
			mu.Lock()
			for _, id := range eventIDs(env) {
				seen[id]++
			}
			mu.Unlock()
			if err := stream.Send(&AuditLogResponse{Success: true}); err != nil {
				return err
			}
		}
		return nil
	})

	c := newTestClient(addr, batchSize)
	c.ackTimeout = 5 * time.Second
	require.NoError(t, c.Start())
	var wg sync.WaitGroup
	for i := range events {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * time.Millisecond)
			_ = c.Export(&AuditLogEvent{Id: fmt.Sprint(i)})
		})
	}
	wg.Wait()
	stopWithin(t, c, 10*time.Second)

	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, seen, events)
	for id, n := range seen {
		assert.Equal(t, 1, n, "event %s", id)
	}
	assert.Zero(t, overlaps.Load(), "batches sent before the previous response")
	assert.Zero(t, oversized.Load(), "batches larger than BatchSize")
}

// A batch the exporter refuses is retried on the same stream and then dropped,
// without holding up the events after it.
func TestRejectedBatchDoesNotBlockLaterEvents(t *testing.T) {
	var streams, rejected atomic.Int32
	got := make(chan []string, 10)
	addr := startExporter(t, func(stream AuditLogService_StreamAuditLogsServer) error {
		streams.Add(1)
		for {
			env, err := stream.Recv()
			if err != nil {
				return err
			}
			resp := &AuditLogResponse{Success: true}
			if env.Events[0].Id == "bad" {
				rejected.Add(1)
				resp = &AuditLogResponse{Error: "bad event"}
			} else {
				got <- eventIDs(env)
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	})

	c := newTestClient(addr, 1)
	require.NoError(t, c.Start())
	require.NoError(t, c.Export(&AuditLogEvent{Id: "bad"}))
	require.NoError(t, c.Export(&AuditLogEvent{Id: "good"}))
	select {
	case ids := <-got:
		assert.Equal(t, []string{"good"}, ids)
	case <-time.After(5 * time.Second):
		t.Fatal("later event was not sent")
	}
	stopWithin(t, c, 5*time.Second)
	assert.EqualValues(t, 3, rejected.Load())
	assert.EqualValues(t, 1, streams.Load())
}

// Stop must also return when nothing listens on the exporter address.
func TestStopReturnsWhenExporterIsDown(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())

	c := newTestClient(addr, 1)
	c.ensureBatchLoop()
	for i := range 3 {
		require.NoError(t, c.Export(&AuditLogEvent{Id: fmt.Sprint(i)}))
	}
	stopWithin(t, c, 5*time.Second)
}
