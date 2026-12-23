package queue

import (
	"bufio"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrFull         = errors.New("queue is full")
	ErrClosed       = errors.New("queue is closed")
	ErrDuplicateJob = errors.New("job ID already exists")
)

type Job[T any] struct {
	ID      string
	Payload T
}

type FsyncPolicy uint8

const (
	FsyncAlways FsyncPolicy = iota
	FsyncOnClose
	FsyncNever
)

type QueueConfig[T any] struct {
	Capacity    int
	Observer    Observer[T]
	WALPath     string
	FsyncPolicy FsyncPolicy
}

type queueItem[T any] struct {
	job      Job[T]
	priority int
	seq      uint64
}

type readyHeap[T any] []*queueItem[T]

func (h readyHeap[T]) Len() int { return len(h) }
func (h readyHeap[T]) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority > h[j].priority
	}
	return h[i].seq < h[j].seq
}
func (h readyHeap[T]) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *readyHeap[T]) Push(x any)   { *h = append(*h, x.(*queueItem[T])) }
func (h *readyHeap[T]) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return x
}

type delayedItem[T any] struct {
	job      Job[T]
	priority int
	seq      uint64
	at       time.Time
}

type delayedHeap[T any] []*delayedItem[T]

func (h delayedHeap[T]) Len() int { return len(h) }
func (h delayedHeap[T]) Less(i, j int) bool {
	if h[i].at.Equal(h[j].at) {
		return h[i].seq < h[j].seq
	}
	return h[i].at.Before(h[j].at)
}
func (h delayedHeap[T]) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *delayedHeap[T]) Push(x any)   { *h = append(*h, x.(*delayedItem[T])) }
func (h *delayedHeap[T]) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return x
}

type walRecord[T any] struct {
	Version   int       `json:"version"`
	Type      string    `json:"type"`
	Job       Job[T]    `json:"job,omitempty"`
	Priority  int       `json:"priority,omitempty"`
	Seq       uint64    `json:"seq,omitempty"`
	NotBefore time.Time `json:"not_before,omitempty"`
	Error     string    `json:"error,omitempty"`
}

type walStore[T any] struct {
	mu     sync.Mutex
	file   *os.File
	path   string
	policy FsyncPolicy
}

func (w *walStore[T]) ensureOpenLocked() error {
	if w == nil || w.file != nil {
		return nil
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	w.file = f
	return nil
}

func openWAL[T any](path string, policy FsyncPolicy) (*walStore[T], map[string]walRecord[T], error) {
	if path == "" {
		return nil, nil, nil
	}
	if policy > FsyncNever {
		return nil, nil, fmt.Errorf("invalid WAL fsync policy %d", policy)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, nil, err
	}
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return nil, nil, err
	}
	active := make(map[string]walRecord[T])
	reader := bufio.NewReader(f)
	var goodOffset int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			if line[len(line)-1] != '\n' {
				break
			}
			var rec walRecord[T]
			decodeErr := json.Unmarshal(line, &rec)
			if decodeErr != nil || rec.Version != 1 || rec.Type == "" {
				break
			}
			valid := true
			switch rec.Type {
			case "enqueue":
				if rec.Job.ID == "" {
					valid = false
				} else {
					active[rec.Job.ID] = rec
				}
			case "ack":
				// An acknowledged but incomplete job is replayed: delivery is at-least-once.
			case "complete", "dead_letter", "cancel":
				delete(active, rec.Job.ID)
			default:
				valid = false
			}
			if !valid {
				break
			}
			goodOffset += int64(len(line))
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				f.Close()
				return nil, nil, readErr
			}
			break
		}
	}
	if err := f.Truncate(goodOffset); err != nil {
		f.Close()
		return nil, nil, err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return nil, nil, err
	}
	return &walStore[T]{file: f, path: path, policy: policy}, active, nil
}
func (w *walStore[T]) append(rec walRecord[T]) error {
	if w == nil {
		return nil
	}
	rec.Version = 1
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("WAL payload is not JSON serializable: %w", err)
	}
	data = append(data, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if err = w.ensureOpenLocked(); err != nil {
		return err
	}
	if _, err = w.file.Write(data); err != nil {
		return err
	}
	if w.policy == FsyncAlways {
		return w.file.Sync()
	}
	return nil
}
func (w *walStore[T]) compact(records []walRecord[T]) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureOpenLocked(); err != nil {
		return err
	}
	if err := w.file.Truncate(0); err != nil {
		return err
	}
	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	for _, rec := range records {
		rec.Version = 1
		rec.Type = "enqueue"
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if _, err = w.file.Write(data); err != nil {
			return err
		}
	}
	if w.policy != FsyncNever {
		if err := w.file.Sync(); err != nil {
			return err
		}
	}
	_, err := w.file.Seek(0, io.SeekEnd)
	return err
}
func (w *walStore[T]) close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	if w.policy == FsyncOnClose {
		if err := w.file.Sync(); err != nil {
			_ = w.file.Close()
			w.file = nil
			return err
		}
	}
	err := w.file.Close()
	w.file = nil
	return err
}

var generatedID atomic.Uint64

func ensureJobID[T any](job Job[T]) Job[T] {
	if job.ID == "" {
		job.ID = fmt.Sprintf("qgo-%d-%d", time.Now().UnixNano(), generatedID.Add(1))
	}
	return job
}

type Queue[T any] struct {
	mu               sync.Mutex
	items            readyHeap[T]
	delayed          delayedHeap[T]
	delayedByID      map[string]*delayedItem[T]
	active           map[string]walRecord[T]
	capacity         int
	closed           bool
	notEmpty         chan struct{}
	notFull          chan struct{}
	changed          chan struct{}
	observer         Observer[T]
	wal              *walStore[T]
	nextSeq          uint64
	schedulerStarted bool
	schedulerDone    chan struct{}
}

func NewQueue[T any](capacity int, observer ...Observer[T]) *Queue[T] {
	var obs Observer[T]
	if len(observer) > 0 {
		obs = observer[0]
	}
	q, _ := NewQueueWithConfig(QueueConfig[T]{Capacity: capacity, Observer: obs})
	return q
}
func NewQueueWithConfig[T any](cfg QueueConfig[T]) (*Queue[T], error) {
	wal, restored, err := openWAL[T](cfg.WALPath, cfg.FsyncPolicy)
	if err != nil {
		return nil, err
	}
	if restored == nil {
		restored = make(map[string]walRecord[T])
	}
	q := &Queue[T]{capacity: cfg.Capacity, observer: cfg.Observer, notEmpty: make(chan struct{}), notFull: make(chan struct{}), changed: make(chan struct{}), delayedByID: make(map[string]*delayedItem[T]), active: restored, wal: wal, schedulerDone: make(chan struct{})}
	heap.Init(&q.items)
	heap.Init(&q.delayed)
	for _, rec := range restored {
		q.nextSeq = max(q.nextSeq, rec.Seq)
		if !rec.NotBefore.IsZero() && rec.NotBefore.After(time.Now()) {
			item := &delayedItem[T]{job: rec.Job, priority: rec.Priority, seq: rec.Seq, at: rec.NotBefore}
			heap.Push(&q.delayed, item)
			q.delayedByID[rec.Job.ID] = item
		} else {
			heap.Push(&q.items, &queueItem[T]{job: rec.Job, priority: rec.Priority, seq: rec.Seq})
		}
	}
	if len(q.items) > 0 {
		q.signalNotEmptyLocked()
	}
	if len(q.delayed) > 0 {
		q.startSchedulerLocked()
	}
	return q, nil
}

func (q *Queue[T]) Enqueue(ctx context.Context, job Job[T]) error {
	return q.EnqueueWithPriority(ctx, job, 0)
}
func (q *Queue[T]) EnqueueWithPriority(ctx context.Context, job Job[T], priority int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	job = ensureJobID(job)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return ErrClosed
		}
		if q.capacity <= 0 || q.items.Len() < q.capacity {
			if _, exists := q.active[job.ID]; exists {
				q.mu.Unlock()
				return ErrDuplicateJob
			}
			q.nextSeq++
			rec := walRecord[T]{Type: "enqueue", Job: job, Priority: priority, Seq: q.nextSeq}
			if err := q.wal.append(rec); err != nil {
				q.mu.Unlock()
				return err
			}
			q.active[job.ID] = rec
			heap.Push(&q.items, &queueItem[T]{job: job, priority: priority, seq: q.nextSeq})
			depth := q.items.Len()
			obs := q.observer
			q.signalNotEmptyLocked()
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
func (q *Queue[T]) TryEnqueue(job Job[T]) error { return q.TryEnqueueWithPriority(job, 0) }
func (q *Queue[T]) TryEnqueueWithPriority(job Job[T], priority int) error {
	job = ensureJobID(job)
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return ErrClosed
	}
	if q.capacity > 0 && q.items.Len() >= q.capacity {
		q.mu.Unlock()
		return ErrFull
	}
	if _, exists := q.active[job.ID]; exists {
		q.mu.Unlock()
		return ErrDuplicateJob
	}
	q.nextSeq++
	rec := walRecord[T]{Type: "enqueue", Job: job, Priority: priority, Seq: q.nextSeq}
	if err := q.wal.append(rec); err != nil {
		q.mu.Unlock()
		return err
	}
	q.active[job.ID] = rec
	heap.Push(&q.items, &queueItem[T]{job: job, priority: priority, seq: q.nextSeq})
	depth, obs := q.items.Len(), q.observer
	q.signalNotEmptyLocked()
	q.mu.Unlock()
	if obs != nil {
		obs.Enqueued(job, depth)
		obs.DepthChanged(depth)
	}
	return nil
}

type DelayedHandle struct {
	queueID string
	q       any
}

func (h *DelayedHandle) Cancel() bool {
	if h == nil || h.q == nil {
		return false
	}
	switch q := h.q.(type) {
	case interface{ CancelDelayed(string) bool }:
		return q.CancelDelayed(h.queueID)
	}
	return false
}
func (q *Queue[T]) EnqueueAfter(ctx context.Context, job Job[T], delay time.Duration, priority int) (*DelayedHandle, error) {
	if delay < 0 {
		delay = 0
	}
	return q.EnqueueAt(ctx, job, time.Now().Add(delay), priority)
}
func (q *Queue[T]) EnqueueAt(ctx context.Context, job Job[T], at time.Time, priority int) (*DelayedHandle, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	job = ensureJobID(job)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil, ErrClosed
	}
	if _, exists := q.active[job.ID]; exists {
		return nil, ErrDuplicateJob
	}
	q.nextSeq++
	rec := walRecord[T]{Type: "enqueue", Job: job, Priority: priority, Seq: q.nextSeq, NotBefore: at}
	if err := q.wal.append(rec); err != nil {
		return nil, err
	}
	q.active[job.ID] = rec
	item := &delayedItem[T]{job: job, priority: priority, seq: q.nextSeq, at: at}
	heap.Push(&q.delayed, item)
	q.delayedByID[job.ID] = item
	q.startSchedulerLocked()
	q.signalChangedLocked()
	return &DelayedHandle{queueID: job.ID, q: q}, nil
}
func (q *Queue[T]) CancelDelayed(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	item, ok := q.delayedByID[id]
	if !ok {
		return false
	}
	if err := q.wal.append(walRecord[T]{Type: "cancel", Job: item.job}); err != nil {
		return false
	}
	delete(q.delayedByID, id)
	delete(q.active, id)
	// Lazy deletion: scheduler skips items no longer present in delayedByID.
	q.signalChangedLocked()
	return true
}
func (q *Queue[T]) startSchedulerLocked() {
	if q.schedulerStarted {
		return
	}
	q.schedulerStarted = true
	go q.schedule()
}
func (q *Queue[T]) schedule() {
	defer close(q.schedulerDone)
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return
		}
		for q.delayed.Len() > 0 {
			item := q.delayed[0]
			if q.delayedByID[item.job.ID] != item {
				heap.Pop(&q.delayed)
				continue
			}
			break
		}
		if q.delayed.Len() == 0 {
			wait := q.changed
			q.mu.Unlock()
			<-wait
			continue
		}
		next := q.delayed[0]
		waitFor := time.Until(next.at)
		if waitFor > 0 {
			wait := q.changed
			q.mu.Unlock()
			timer := time.NewTimer(waitFor)
			select {
			case <-timer.C:
			case <-wait:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			}
			continue
		}
		if q.capacity > 0 && q.items.Len() >= q.capacity {
			wait := q.notFull
			q.mu.Unlock()
			<-wait
			continue
		}
		heap.Pop(&q.delayed)
		delete(q.delayedByID, next.job.ID)
		heap.Push(&q.items, &queueItem[T]{job: next.job, priority: next.priority, seq: next.seq})
		depth := q.items.Len()
		obs := q.observer
		q.signalNotEmptyLocked()
		q.mu.Unlock()
		if obs != nil {
			obs.Enqueued(next.job, depth)
			obs.DepthChanged(depth)
		}
	}
}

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
		if q.items.Len() > 0 {
			item := heap.Pop(&q.items).(*queueItem[T])
			if err := q.wal.append(walRecord[T]{Type: "ack", Job: item.job}); err != nil {
				heap.Push(&q.items, item)
				q.mu.Unlock()
				return zero, err
			}
			depth := q.items.Len()
			obs := q.observer
			q.signalNotFullLocked()
			q.mu.Unlock()
			if obs != nil {
				obs.Dequeued(item.job, depth)
				obs.DepthChanged(depth)
			}
			return item.job, nil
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
func (q *Queue[T]) Complete(job Job[T]) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.active[job.ID]; !ok {
		return nil
	}
	if err := q.wal.append(walRecord[T]{Type: "complete", Job: job}); err != nil {
		return err
	}
	delete(q.active, job.ID)
	return nil
}
func (q *Queue[T]) DeadLetter(job Job[T], cause error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.active[job.ID]; !ok {
		return nil
	}
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	if err := q.wal.append(walRecord[T]{Type: "dead_letter", Job: job, Error: message}); err != nil {
		return err
	}
	delete(q.active, job.ID)
	return nil
}
func (q *Queue[T]) CloseWithError() error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.signalNotEmptyLocked()
		q.signalNotFullLocked()
		q.signalChangedLocked()
	}
	records := make([]walRecord[T], 0, len(q.active))
	for _, rec := range q.active {
		records = append(records, rec)
	}
	started := q.schedulerStarted
	q.mu.Unlock()
	if started {
		<-q.schedulerDone
	}
	q.mu.Lock()
	records = records[:0]
	for _, rec := range q.active {
		records = append(records, rec)
	}
	err := q.wal.compact(records)
	q.mu.Unlock()
	closeErr := q.wal.close()
	if err != nil {
		return err
	}
	return closeErr
}
func (q *Queue[T]) Close() { _ = q.CloseWithError() }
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
func (q *Queue[T]) Len() int              { q.mu.Lock(); defer q.mu.Unlock(); return q.items.Len() }
func (q *Queue[T]) Capacity() int         { return q.capacity }
func (q *Queue[T]) Closed() bool          { q.mu.Lock(); defer q.mu.Unlock(); return q.closed }
func (q *Queue[T]) signalNotEmptyLocked() { close(q.notEmpty); q.notEmpty = make(chan struct{}) }
func (q *Queue[T]) signalNotFullLocked()  { close(q.notFull); q.notFull = make(chan struct{}) }
func (q *Queue[T]) signalChangedLocked()  { close(q.changed); q.changed = make(chan struct{}) }
