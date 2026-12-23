package tests

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/all-braws-no-brains/QGo/pkg/queue"
)

func TestQueueFIFOAndCapacity(t *testing.T) {
	q := queue.NewQueue[int](2)
	for i := 1; i <= 2; i++ {
		if err := q.TryEnqueue(queue.Job[int]{ID: string(rune('0' + i)), Payload: i}); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.TryEnqueue(queue.Job[int]{Payload: 3}); !errors.Is(err, queue.ErrFull) {
		t.Fatalf("expected ErrFull, got %v", err)
	}
	for want := 1; want <= 2; want++ {
		got, err := q.Dequeue(context.Background())
		if err != nil || got.Payload != want {
			t.Fatalf("dequeue = %#v, %v; want payload %d", got, err, want)
		}
	}
}

func TestQueueBackpressureAndCancellation(t *testing.T) {
	q := queue.NewQueue[int](1)
	if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: 1}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := q.Enqueue(ctx, queue.Job[int]{Payload: 2})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if got := q.Len(); got != 1 {
		t.Fatalf("queue len = %d, want 1", got)
	}
}

func TestDequeueCancellationAndCloseDrain(t *testing.T) {
	q := queue.NewQueue[int](2)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := q.Dequeue(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	_ = q.Enqueue(context.Background(), queue.Job[int]{Payload: 7})
	q.Close()
	job, err := q.Dequeue(context.Background())
	if err != nil || job.Payload != 7 {
		t.Fatalf("drain got %#v, %v", job, err)
	}
	if _, err := q.Dequeue(context.Background()); !errors.Is(err, queue.ErrClosed) {
		t.Fatalf("expected ErrClosed, got %v", err)
	}
	if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: 8}); !errors.Is(err, queue.ErrClosed) {
		t.Fatalf("enqueue after close = %v", err)
	}
}

func TestQueueConcurrentProducersConsumers(t *testing.T) {
	const producers, each = 4, 500
	q := queue.NewQueue[int](32)
	var produced sync.WaitGroup
	var consumed atomic.Int64
	for p := 0; p < producers; p++ {
		produced.Add(1)
		go func(base int) {
			defer produced.Done()
			for i := 0; i < each; i++ {
				if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: base*each + i}); err != nil {
					t.Errorf("enqueue: %v", err)
					return
				}
			}
		}(p)
	}
	var consumers sync.WaitGroup
	for i := 0; i < 4; i++ {
		consumers.Add(1)
		go func() {
			defer consumers.Done()
			for {
				_, err := q.Dequeue(context.Background())
				if errors.Is(err, queue.ErrClosed) {
					return
				}
				if err != nil {
					t.Errorf("dequeue: %v", err)
					return
				}
				consumed.Add(1)
			}
		}()
	}
	produced.Wait()
	q.Close()
	consumers.Wait()
	if got := consumed.Load(); got != producers*each {
		t.Fatalf("consumed %d jobs, want %d", got, producers*each)
	}
}

func BenchmarkQueueEnqueueDequeue(b *testing.B) {
	q := queue.NewQueue[int](0)
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := q.Enqueue(ctx, queue.Job[int]{Payload: i}); err != nil {
			b.Fatal(err)
		}
		if _, err := q.Dequeue(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func TestQueueObserverEvents(t *testing.T) {
	var enqueued, dequeued, depthChanges atomic.Int32
	observer := queue.ObserverFuncs[int]{
		EnqueuedFunc:     func(queue.Job[int], int) { enqueued.Add(1) },
		DequeuedFunc:     func(queue.Job[int], int) { dequeued.Add(1) },
		DepthChangedFunc: func(int) { depthChanges.Add(1) },
	}
	q := queue.NewQueue[int](2, observer)
	if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: 9}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Dequeue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if enqueued.Load() != 1 || dequeued.Load() != 1 || depthChanges.Load() != 2 {
		t.Fatalf("observer counts enqueue=%d dequeue=%d depth=%d",
			enqueued.Load(), dequeued.Load(), depthChanges.Load())
	}
}
