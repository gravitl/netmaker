package batch

import (
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/gravitl/netmaker/grpc/options"
	"google.golang.org/protobuf/proto"
)

const maxPendingBytes = 32 << 20

type pending[E any] struct {
	events []E
	bytes  int
}

type Queue[E proto.Message] struct {
	name            string
	limit, overhead int
	mu              sync.Mutex
	batches         []pending[E]
	used            int
	firstDrop       time.Time
	dropped         uint64
}

func NewQueue[E proto.Message](name string, size int) *Queue[E] {
	t := reflect.TypeFor[E]()
	return &Queue[E]{name: name, limit: max(1, size), overhead: int(t.Elem().Size() + t.Size())}
}

func (q *Queue[E]) Push(event E) bool {
	size := proto.Size(event)
	q.mu.Lock()
	defer q.mu.Unlock()
	if size > maxPendingBytes-q.used-q.overhead {
		if q.dropped == 0 {
			q.firstDrop = time.Now()
		}
		q.dropped++
		return false
	}
	size += q.overhead
	q.used += size
	if len(q.batches) == 0 || len(q.batches[len(q.batches)-1].events) == q.limit {
		q.batches = append(q.batches, pending[E]{})
	}
	b := &q.batches[len(q.batches)-1]
	b.events = append(b.events, event)
	b.bytes += size
	return len(q.batches) == 1 && len(b.events) == q.limit
}

func (q *Queue[E]) Report(final bool) {
	q.mu.Lock()
	n, first := q.dropped, q.firstDrop
	if n == 0 || (!final && time.Since(first) < options.DefaultBatchTime) {
		q.mu.Unlock()
		return
	}
	q.dropped = 0
	q.mu.Unlock()
	slog.Error("gRPC batch queue overflow", "client", q.name, "first_drop", first, "dropped", n)
}

func (q *Queue[E]) Flush(send func([]E) error) {
	q.mu.Lock()
	batches := q.batches
	q.batches = nil
	q.mu.Unlock()
	q.Report(false)
	for i := range batches {
		b := &batches[i]
		if err := send(b.events); err != nil {
			fmt.Printf("[%s] permanently dropped batch: %v\n", q.name, err)
		}
		b.events = nil
		q.mu.Lock()
		q.used -= b.bytes
		q.mu.Unlock()
		q.Report(false)
	}
}
