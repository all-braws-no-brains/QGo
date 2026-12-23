# QGo

QGo is a small generic, in-process Go queue and worker pool. It provides bounded backpressure, context-aware producers and consumers, retry with capped exponential backoff, a dead-letter queue, and optional metrics hooks.

QGo is an embedded library, not a distributed broker. It has no persistence or cross-process delivery. Jobs are lost if the process exits before they complete.

## Install

~~~sh
go get github.com/all-braws-no-brains/QGo
~~~

Requires Go 1.23 or newer.

## Quick start

~~~go
q := queue.NewQueue[string](256) // capacity 0 means unbounded
dlq := queue.NewDeadLetterQueue[string]()

pool, err := queue.NewWorkerPool(q,
    func(ctx context.Context, job queue.Job[string]) error {
        return handle(ctx, job.Payload)
    },
    queue.PoolConfig[string]{
        Workers: 8,
        Retry: queue.RetryPolicy{
            MaxAttempts: 4,
            InitialDelay: 100 * time.Millisecond,
            MaxDelay: 2 * time.Second,
            Multiplier: 2,
        },
        DLQ: dlq,
    },
)
if err != nil { log.Fatal(err) }
if err := pool.Start(ctx); err != nil { log.Fatal(err) }

if err := q.Enqueue(ctx, queue.Job[string]{ID: "job-1", Payload: "work"}); err != nil {
    log.Fatal(err)
}

// Graceful shutdown closes the queue and drains already accepted jobs.
shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()
if err := pool.Shutdown(shutdownCtx, true); err != nil { log.Fatal(err) }
~~~

## Queue semantics

- NewQueue[T](capacity) creates a FIFO. Positive capacity is bounded; zero or negative capacity is unbounded.
- Enqueue(ctx, job) waits for capacity and returns context cancellation or ErrClosed.
- TryEnqueue(job) never waits and returns ErrFull when a bounded queue is full.
- Dequeue(ctx) waits for a job. After Close, existing jobs are drained before ErrClosed is returned.
- Close is idempotent. It rejects new jobs and wakes blocked producers and consumers.

## Worker pool

- Handler errors trigger retries. MaxAttempts includes the first attempt.
- Retry delays grow exponentially and are capped by MaxDelay.
- AttemptTimeout optionally limits each handler attempt.
- Exhausted jobs are stored in DeadLetterQueue and remain inspectable through All, Pop and Len.
- Shutdown(ctx, true) closes the queue and drains accepted jobs. Shutdown(ctx, false) cancels in-flight work.
- A canceled parent context stops workers and closes the queue.
- The caller owns the queue and should not enqueue after shutdown begins.

## Metrics

Pass an Observer[T] to NewQueue or PoolConfig. ObserverFuncs[T] lets callers provide only the callbacks they need: Enqueued, Dequeued, Succeeded, Retried, DeadLettered and DepthChanged. Callbacks run synchronously and must be fast and concurrency-safe.

## SMTP example

The optional example in cmd/example sends one email when SMTP_TO is set. Configure SMTP_HOST, SMTP_PORT, SMTP_FROM and QGO_SMTP_PASSWORD (or SMTP_PASSWORD). No credentials are stored in the repository.

~~~sh
SMTP_HOST=smtp.example.com SMTP_PORT=587 SMTP_FROM=sender@example.com SMTP_TO=recipient@example.com QGO_SMTP_PASSWORD='...' go run ./cmd/example
~~~

## Verify

~~~sh
go test ./...
go test -race ./...
go vet ./...
go test -run '^$' -bench . ./...
~~~

## Guarantees and limitations

QGo provides in-process FIFO ordering, bounded queue capacity when configured, context-aware blocking, concurrent producer/consumer safety, worker retries, and an in-memory DLQ. It does not guarantee durability, exactly-once processing, distributed coordination, or recovery after process failure. Handlers should be idempotent when retrying external side effects.

## License

See LICENSE.
