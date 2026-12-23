package tests

import (
	"context"
	"testing"

	"github.com/all-braws-no-brains/QGo/pkg/queue"
)

func BenchmarkWorkerPoolThroughput(b *testing.B) {
	q := queue.NewQueue[int](b.N)
	pool, err := queue.NewWorkerPool(q, func(context.Context, queue.Job[int]) error { return nil }, queue.PoolConfig[int]{Workers: 4})
	if err != nil {
		b.Fatal(err)
	}
	if err := pool.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < b.N; i++ {
		if err := q.Enqueue(context.Background(), queue.Job[int]{Payload: i}); err != nil {
			b.Fatal(err)
		}
	}
	q.Close()
	if err := pool.Wait(context.Background()); err != nil {
		b.Fatal(err)
	}
}
