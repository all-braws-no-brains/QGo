package tests

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/all-braws-no-brains/QGo/pkg/queue"
)

func TestWorkerPoolRetryAndDeadLetter(t *testing.T) {
	q := queue.NewQueue[int](8)
	dlq := queue.NewDeadLetterQueue[int]()
	var calls atomic.Int32
	pool, err := queue.NewWorkerPool(q, func(context.Context, queue.Job[int]) error {
		calls.Add(1)
		return errors.New("always fails")
	}, queue.PoolConfig[int]{
		Workers: 2,
		Retry:   queue.RetryPolicy{MaxAttempts: 3, InitialDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond},
		DLQ:     dlq,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(context.Background(), queue.Job[int]{ID: "failed", Payload: 42}); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(2 * time.Second)
	for dlq.Len() == 0 {
		select {
		case <-deadline:
			t.Fatal("job did not reach DLQ")
		case <-time.After(time.Millisecond):
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := pool.Shutdown(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("handler calls = %d, want 3", got)
	}
	entries := dlq.All()
	if len(entries) != 1 || entries[0].Attempts != 3 || entries[0].Err == nil {
		t.Fatalf("unexpected DLQ entries: %#v", entries)
	}
}

func TestWorkerPoolGracefulDrainAndMetrics(t *testing.T) {
	q := queue.NewQueue[int](8)
	var succeeded atomic.Int32
	observer := queue.ObserverFuncs[int]{
		SucceededFunc: func(queue.Job[int], int) { succeeded.Add(1) },
	}
	pool, err := queue.NewWorkerPool(q, func(context.Context, queue.Job[int]) error { return nil }, queue.PoolConfig[int]{
		Workers: 3, Retry: queue.DefaultRetryPolicy(), Observer: observer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: i}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := pool.Shutdown(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := succeeded.Load(); got != 5 {
		t.Fatalf("success callbacks = %d, want 5", got)
	}
}

func TestWorkerPoolImmediateCancellation(t *testing.T) {
	q := queue.NewQueue[int](2)
	started := make(chan struct{})
	pool, err := queue.NewWorkerPool(q, func(ctx context.Context, _ queue.Job[int]) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}, queue.PoolConfig[int]{Workers: 1, Retry: queue.DefaultRetryPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := pool.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerPoolParentCancellation(t *testing.T) {
	q := queue.NewQueue[int](2)
	started := make(chan struct{})
	parent, cancelParent := context.WithCancel(context.Background())
	pool, err := queue.NewWorkerPool(q, func(ctx context.Context, _ queue.Job[int]) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}, queue.PoolConfig[int]{Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Start(parent); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	cancelParent()
	waitCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := pool.Wait(waitCtx); err != nil {
		t.Fatal(err)
	}
	if !q.Closed() {
		t.Fatal("parent cancellation should close the queue")
	}
}
