package queue

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	ErrPoolStarted = errors.New("worker pool already started")
	ErrPoolStopped = errors.New("worker pool is stopped")
)

// Handler processes one job. Returning an error triggers the configured retry
// policy; after the final failed attempt the job is moved to the DLQ.
type Handler[T any] func(context.Context, Job[T]) error

// PoolConfig configures workers, retry behavior, dead letters and metrics.
type PoolConfig[T any] struct {
	Workers  int
	Retry    RetryPolicy
	DLQ      *DeadLetterQueue[T]
	Observer Observer[T]
}

// WorkerPool processes jobs concurrently from a Queue.
type WorkerPool[T any] struct {
	queue   *Queue[T]
	handler Handler[T]
	config  PoolConfig[T]

	mu       sync.Mutex
	started  bool
	stopping bool
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	done     chan struct{}
}

// NewWorkerPool constructs a pool. Call Start before Shutdown or Wait.
func NewWorkerPool[T any](q *Queue[T], handler Handler[T], config PoolConfig[T]) (*WorkerPool[T], error) {
	if q == nil {
		return nil, errors.New("queue is required")
	}
	if handler == nil {
		return nil, errors.New("handler is required")
	}
	if config.Workers < 1 {
		return nil, errors.New("workers must be greater than zero")
	}
	if config.Retry == (RetryPolicy{}) {
		config.Retry = DefaultRetryPolicy()
	} else {
		config.Retry = config.Retry.normalized()
	}
	if config.DLQ == nil {
		config.DLQ = NewDeadLetterQueue[T]()
	}
	q.setObserver(config.Observer)
	return &WorkerPool[T]{
		queue: q, handler: handler, config: config, done: make(chan struct{}),
	}, nil
}

// Start launches the configured workers. It can be called only once.
func (p *WorkerPool[T]) Start(parent context.Context) error {
	if parent == nil {
		parent = context.Background()
	}
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return ErrPoolStarted
	}
	p.started = true
	p.ctx, p.cancel = context.WithCancel(parent)
	for i := 0; i < p.config.Workers; i++ {
		p.wg.Add(1)
		go p.worker()
	}
	p.mu.Unlock()

	// Parent cancellation closes the queue so producers unblock and workers exit.
	go func() {
		<-p.ctx.Done()
		p.queue.Close()
	}()
	go func() {
		p.wg.Wait()
		_ = p.queue.CloseWithError()
		p.cancel()
		close(p.done)
	}()
	return nil
}

func (p *WorkerPool[T]) worker() {
	defer p.wg.Done()
	for {
		job, err := p.queue.Dequeue(p.ctx)
		if err != nil {
			return
		}
		p.process(job)
		if p.ctx.Err() != nil {
			return
		}
	}
}

func (p *WorkerPool[T]) process(job Job[T]) {
	policy := p.config.Retry.normalized()
	var lastErr error
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if p.ctx.Err() != nil {
			return
		}

		attemptCtx := p.ctx
		cancel := func() {}
		if policy.AttemptTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(p.ctx, policy.AttemptTimeout)
		}
		err := p.handler(attemptCtx, job)
		cancel()
		if err == nil {
			// A failed WAL completion leaves the job recoverable after restart.
			if completeErr := p.queue.Complete(job); completeErr == nil && p.config.Observer != nil {
				p.config.Observer.Succeeded(job, attempt)
			}
			return
		}
		lastErr = err
		if p.ctx.Err() != nil {
			return
		}
		if attempt == policy.MaxAttempts {
			break
		}
		if p.config.Observer != nil {
			p.config.Observer.Retried(job, attempt, err)
		}
		if !waitRetry(p.ctx, policy.delayAfter(attempt)) {
			return
		}
	}

	entry := DeadLetter[T]{Job: job, Attempts: policy.MaxAttempts, Err: lastErr, FailedAt: time.Now()}
	_ = p.queue.DeadLetter(job, lastErr)
	p.config.DLQ.Add(entry)
	if p.config.Observer != nil {
		p.config.Observer.DeadLettered(entry)
	}
}

func waitRetry(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Shutdown closes the queue. If drain is true, queued jobs are processed before
// workers exit; otherwise the pool cancels in-flight work immediately.
// A timeout cancels the pool and returns ctx.Err().
func (p *WorkerPool[T]) Shutdown(ctx context.Context, drain bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if !p.started {
		p.mu.Unlock()
		return ErrPoolStopped
	}
	if !p.stopping {
		p.stopping = true
		p.queue.Close()
		if !drain {
			p.cancel()
		}
	}
	p.mu.Unlock()

	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		p.cancel()
		return ctx.Err()
	}
}

// Wait blocks until all workers have exited or the supplied context expires.
func (p *WorkerPool[T]) Wait(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *WorkerPool[T]) DeadLetters() *DeadLetterQueue[T] {
	return p.config.DLQ
}
