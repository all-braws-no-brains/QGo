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

## Priority scheduling

Existing `Enqueue` and `TryEnqueue` calls use priority `0`. Use the additive priority methods when ordering matters. Larger integer values run first; jobs at the same priority retain FIFO order.

~~~go
_ = q.EnqueueWithPriority(ctx, queue.Job[string]{ID: "urgent", Payload: "page on-call"}, 100)
_ = q.EnqueueWithPriority(ctx, queue.Job[string]{ID: "normal", Payload: "refresh cache"}, 0)
~~~

## Delayed jobs

`EnqueueAfter` and `EnqueueAt` accept a priority and return a `DelayedHandle`. Call `Cancel` before promotion to cancel a scheduled job. A single timer-driven scheduler promotes due jobs; it does not poll. Closing a queue stops the scheduler and leaves unpromoted delayed jobs pending in the optional WAL. Without a WAL, pending delayed jobs are process-local and are discarded on process exit.

~~~go
handle, err := q.EnqueueAfter(ctx, queue.Job[string]{ID: "digest", Payload: "send daily digest"}, 30*time.Minute, 5)
if err != nil { log.Fatal(err) }
// handle.Cancel() returns true only if the job was still delayed.
~~~

## Optional write-ahead log

Persistence is disabled by default. Enable it with `NewQueueWithConfig`; payloads must be JSON-serializable. Unsupported payloads are rejected at enqueue rather than silently dropped. WAL files are created with owner-only permissions. `FsyncAlways` syncs each record, `FsyncOnClose` syncs at clean close, and `FsyncNever` leaves syncing to the operating system.

~~~go
q, err := queue.NewQueueWithConfig(queue.QueueConfig[Email]{
    Capacity: 256,
    WALPath: "./state/qgo.wal",
    FsyncPolicy: queue.FsyncAlways,
})
if err != nil { log.Fatal(err) }
// Dequeue writes an ack. After successful processing call q.Complete(job).
// WorkerPool does this automatically and records exhausted jobs as dead letters.
if err := q.CloseWithError(); err != nil { log.Fatal(err) }
~~~

Replay restores enqueued jobs that have not reached `complete`, `dead_letter`, or `cancel`. An acknowledged but incomplete job is restored for at-least-once delivery. The first malformed or truncated tail record is ignored and truncated. Clean close compacts the WAL to the remaining pending jobs. A WAL-enabled queue can still be drained after Close; call CloseWithError again after manual draining to compact and close the reopened WAL. WorkerPool performs this final compaction automatically. This is local, single-process persistence, not a distributed broker or exactly-once guarantee; handlers should be idempotent. A crash after an external side effect but before `Complete` can cause that side effect to run again.
