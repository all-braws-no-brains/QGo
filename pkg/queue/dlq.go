package queue

import (
	"sync"
	"time"
)

// DeadLetter records a job that exhausted its retry attempts.
type DeadLetter[T any] struct {
	Job      Job[T]
	Attempts int
	Err      error
	FailedAt time.Time
}

// DeadLetterQueue is a concurrency-safe in-memory failure store.
type DeadLetterQueue[T any] struct {
	mu      sync.Mutex
	entries []DeadLetter[T]
}

func NewDeadLetterQueue[T any]() *DeadLetterQueue[T] {
	return &DeadLetterQueue[T]{}
}

func (q *DeadLetterQueue[T]) Add(entry DeadLetter[T]) {
	q.mu.Lock()
	q.entries = append(q.entries, entry)
	q.mu.Unlock()
}

// All returns a snapshot of all dead-letter entries.
func (q *DeadLetterQueue[T]) All() []DeadLetter[T] {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]DeadLetter[T](nil), q.entries...)
}

// Pop removes and returns the oldest dead-letter entry.
func (q *DeadLetterQueue[T]) Pop() (DeadLetter[T], bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.entries) == 0 {
		return DeadLetter[T]{}, false
	}
	entry := q.entries[0]
	q.entries[0] = DeadLetter[T]{}
	q.entries = q.entries[1:]
	return entry, true
}

func (q *DeadLetterQueue[T]) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.entries)
}
