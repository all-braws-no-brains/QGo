package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/all-braws-no-brains/QGo/pkg/queue"
)

func TestPriorityOrderingAndStableFIFO(t *testing.T) {
	q := queue.NewQueue[int](0)
	for _, item := range []struct {
		id   string
		p, v int
	}{
		{"low-1", 1, 1}, {"high-1", 9, 2}, {"mid", 4, 3}, {"high-2", 9, 4}, {"low-2", 1, 5},
	} {
		if err := q.EnqueueWithPriority(context.Background(), queue.Job[int]{ID: item.id, Payload: item.v}, item.p); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []int{2, 4, 3, 1, 5} {
		got, err := q.Dequeue(context.Background())
		if err != nil || got.Payload != want {
			t.Fatalf("dequeue=(%v,%v), want %d", got.Payload, err, want)
		}
	}
}

func TestDelayedPromotionAndCancellation(t *testing.T) {
	q := queue.NewQueue[int](0)
	cancelled, err := q.EnqueueAfter(context.Background(), queue.Job[int]{ID: "cancel-me", Payload: 1}, 40*time.Millisecond, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !cancelled.Cancel() {
		t.Fatal("expected delayed cancellation to succeed")
	}
	if _, err := q.EnqueueAfter(context.Background(), queue.Job[int]{ID: "later", Payload: 2}, 35*time.Millisecond, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := q.Dequeue(ctx)
	if err != nil || got.Payload != 2 {
		t.Fatalf("delayed dequeue=(%v,%v)", got.Payload, err)
	}
	if q.CancelDelayed("later") {
		t.Fatal("promoted job must not be cancellable as delayed")
	}
	q.Close()
}

func TestCloseLeavesPendingDelayedJobForWALReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.wal")
	q, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path, FsyncPolicy: queue.FsyncAlways})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.EnqueueAfter(context.Background(), queue.Job[int]{ID: "future", Payload: 77}, time.Hour, 3); err != nil {
		t.Fatal(err)
	}
	if err := q.CloseWithError(); err != nil {
		t.Fatal(err)
	}
	reopened, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path, FsyncPolicy: queue.FsyncAlways})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Len() != 0 {
		t.Fatalf("future job promoted early: len=%d", reopened.Len())
	}
	reopened.Close()
}

func TestWALReplaysAcknowledgedIncompleteJob(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.wal")
	type record struct {
		Version  int            `json:"version"`
		Type     string         `json:"type"`
		Job      queue.Job[int] `json:"job,omitempty"`
		Priority int            `json:"priority,omitempty"`
		Seq      uint64         `json:"seq,omitempty"`
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	if err := enc.Encode(record{Version: 1, Type: "enqueue", Job: queue.Job[int]{ID: "crash-job", Payload: 42}, Priority: 8, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(record{Version: 1, Type: "ack", Job: queue.Job[int]{ID: "crash-job"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	q, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path, FsyncPolicy: queue.FsyncAlways})
	if err != nil {
		t.Fatal(err)
	}
	got, err := q.Dequeue(context.Background())
	if err != nil || got.ID != "crash-job" || got.Payload != 42 {
		t.Fatalf("replayed=(%#v,%v)", got, err)
	}
	if err := q.Complete(got); err != nil {
		t.Fatal(err)
	}
	if err := q.CloseWithError(); err != nil {
		t.Fatal(err)
	}
	q2, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, err := q2.Dequeue(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("completed job replayed: %v", err)
	}
}

func TestWALTruncatedTailIsIgnoredAndTruncated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tail.wal")
	valid := `{"version":1,"type":"enqueue","job":{"ID":"ok","Payload":5},"priority":2,"seq":1}` + "\n"
	if err := os.WriteFile(path, []byte(valid+`{"version":1,"type":"enqueue","job":`), 0600); err != nil {
		t.Fatal(err)
	}
	q, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path})
	if err != nil {
		t.Fatal(err)
	}
	if q.Len() != 1 {
		t.Fatalf("restored len=%d, want 1", q.Len())
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(len(valid)) {
		t.Fatalf("WAL size after recovery=%d, want valid prefix %d", info.Size(), len(valid))
	}
	if err := q.CloseWithError(); err != nil {
		t.Fatal(err)
	}
}

func TestWALRecordsDeadLetterTransition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dead.wal")
	q, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path, FsyncPolicy: queue.FsyncAlways})
	if err != nil {
		t.Fatal(err)
	}
	job := queue.Job[int]{ID: "dead", Payload: 9}
	if err := q.Enqueue(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	got, err := q.Dequeue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.DeadLetter(got, errors.New("permanent failure")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("dead_letter")) {
		t.Fatal("WAL missing dead-letter transition")
	}
	if err := q.CloseWithError(); err != nil {
		t.Fatal(err)
	}
}

func TestWALRejectsInvalidFsyncPolicy(t *testing.T) {
	_, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: filepath.Join(t.TempDir(), "q.wal"), FsyncPolicy: queue.FsyncPolicy(99)})
	if err == nil {
		t.Fatal("expected invalid fsync policy error")
	}
}

func TestWALCloseStillAllowsDrainAndCompletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "close-drain.wal")
	q, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path, FsyncPolicy: queue.FsyncAlways})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(context.Background(), queue.Job[int]{ID: "drain-me", Payload: 11}); err != nil {
		t.Fatal(err)
	}
	q.Close()
	job, err := q.Dequeue(context.Background())
	if err != nil || job.Payload != 11 {
		t.Fatalf("drain=(%#v,%v)", job, err)
	}
	if err := q.Complete(job); err != nil {
		t.Fatal(err)
	}
	if err := q.CloseWithError(); err != nil {
		t.Fatal(err)
	}
	reopened, err := queue.NewQueueWithConfig(queue.QueueConfig[int]{WALPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := reopened.Dequeue(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("completed job replayed: %v", err)
	}
}
