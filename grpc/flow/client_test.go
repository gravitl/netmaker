package flow

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/gravitl/netmaker/grpc/options"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type recordingServer struct {
	UnimplementedFlowServiceServer
	streams chan FlowService_StreamFlowsServer
}

func (s recordingServer) StreamFlows(stream FlowService_StreamFlowsServer) error {
	select {
	case s.streams <- stream:
		<-stream.Context().Done()
	case <-stream.Context().Done():
	}
	return stream.Context().Err()
}

func startFlowBatch(t *testing.T, size int) (*GrpcClient, FlowService_StreamFlowsServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	streams := make(chan FlowService_StreamFlowsServer, 1)
	RegisterFlowServiceServer(srv, recordingServer{streams: streams})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	watchdog := time.AfterFunc(15*time.Second, srv.Stop)
	t.Cleanup(func() { watchdog.Stop() })
	c := NewGrpcClient(lis.Addr().String(), options.WithBatchSize(size), options.WithBatchTime(10*time.Millisecond))
	require.NoError(t, c.Start())
	require.NoError(t, c.Export(&FlowEvent{FlowId: "hold"}))
	require.Eventually(t, func() bool { return len(streams) > 0 }, time.Second, time.Millisecond)
	stream := <-streams
	_, err = stream.Recv()
	require.NoError(t, err)
	return c, stream
}

func TestFlowQueueLimit(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	const total = 200_000
	c, stream := startFlowBatch(t, total+1)
	var longest time.Duration
	for i := range total {
		start := time.Now()
		if err := c.Export(&FlowEvent{FlowId: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
		longest = max(longest, time.Since(start))
	}
	require.Less(t, longest, time.Second)
	require.NoError(t, stream.Send(&FlowResponse{Success: true}))
	batch, err := stream.Recv()
	require.NoError(t, err)
	require.NoError(t, stream.Send(&FlowResponse{Success: true}))
	require.NoError(t, c.Stop())
	n := len(batch.Events)
	require.Greater(t, n, options.DefaultBatchSize)
	require.Less(t, n, total)
	for i, e := range batch.Events {
		if e.FlowId != strconv.Itoa(i) {
			t.Fatalf("event %d: got %s", i, e.FlowId)
		}
	}
	var summary struct{ Dropped int }
	require.NoError(t, json.Unmarshal(logs.Bytes(), &summary))
	require.Equal(t, total-n, summary.Dropped)
}
