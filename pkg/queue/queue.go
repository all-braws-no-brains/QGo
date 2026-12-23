package queue

import (
	"context"
	"errors"
	"sync"
)

var (
	ErrFull   = errors.New("queue is full")
	ErrClosed = errors.New("queue is closed")
)

// Job is a typed unit of work submitted to a Queue.
type Job[T any] struct {
	ID      string
	Payload T
}

// Queue is a concurrency-safe in-process FIFO. A capacity of zero means
// unbounded. A positive capacity applies backpressure to Enqueue.
type Queue[T any] struct {
	mu       sync.Mutex
	items    []Job[T]
	capacity int
	closed   bool
	notEmpty chan struct{}
	notFull  chan struct{}
	observer Observer[T]
}

// NewQueue creates a FIFO queue. Capacity zero or less means unbounded.
func NewQueue[T any](capacity int, observer ...Observer[T]) *Queue[T] {
	var obs Observer[T]
	if len(observer) > 0 {
		obs = observer[0]
	}
	return &Queue[T]{
		capacity: capacity,
		notEmpty: make(chan struct{}),
		notFull:  make(chan struct{}),
		observer: obs,
	}
}

// Enqueue adds a job, waiting for capacity or context cancellation.
func (q *Queue[T]) Enqueue(ctx context.Context, job Job[T]) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return ErrClosed
		}
		if q.capacity <= 0 || len(q.items) < q.capacity {
			q.items = append(q.items, job)
			depth := len(q.items)
			close(q.notEmpty)
			q.notEmpty = make(chan struct{})
			obs := q.observer
			q.mu.Unlock()
			if obs != nil {
				obs.Enqueued(job, depth)
				obs.DepthChanged(depth)
			}
			return nil
		}
		wait := q.notFull
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

// TryEnqueue adds a job without waiting. It returns ErrFull when at capacity.
func (q *Queue[T]) TryEnqueue(job Job[T]) error {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return ErrClosed
	}
	if q.capacity > 0 && len(q.items) >= q.capacity {
		q.mu.Unlock()
		return ErrFull
	}
	q.items = append(q.items, job)
	depth := len(q.items)
	close(q.notEmpty)
	q.notEmpty = make(chan struct{})
	obs := q.observer
	q.mu.Unlock()
	if obs != nil {
		obs.Enqueued(job, depth)
		obs.DepthChanged(depth)
	}
	return nil
}

// Dequeue removes the oldest job, waiting for a job or context cancellation.
// After Close, queued jobs remain available and are drained before ErrClosed.
func (q *Queue[T]) Dequeue(ctx context.Context) (Job[T], error) {
	var zero Job[T]
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		q.mu.Lock()
		if len(q.items) > 0 {
			job := q.items[0]
			q.items[0] = zero
			q.items = q.items[1:]
			depth := len(q.items)
			if !q.closed {
				close(q.notFull)
				q.notFull = make(chan struct{})
			}
			obs := q.observer
			q.mu.Unlock()
			if obs != nil {
				obs.Dequeued(job, depth)
				obs.DepthChanged(depth)
			}
			return job, nil
		}
		if q.closed {
			q.mu.Unlock()
			return zero, ErrClosed
		}
		wait := q.notEmpty
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-wait:
		}
	}
}

// Close prevents future enqueues and wakes blocked producers and consumers.
// It is idempotent. Consumers can still drain jobs already in the queue.
func (q *Queue[T]) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	close(q.notEmpty)
	close(q.notFull)
}

// setObserver attaches an observer only when the queue does not already
// have one. It is used by WorkerPool so one observer can receive queue events.
func (q *Queue[T]) setObserver(observer Observer[T]) {
	if observer == nil {
		return
	}
	q.mu.Lock()
	if q.observer == nil {
		q.observer = observer
	}
	q.mu.Unlock()
}

// Len returns the number of jobs currently waiting in the queue.
func (q *Queue[T]) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Capacity returns the configured capacity; zero or less means unbounded.
func (q *Queue[T]) Capacity() int {
	return q.capacity
}

// Closed reports whether the queue has been closed.
func (q *Queue[T]) Closed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}
