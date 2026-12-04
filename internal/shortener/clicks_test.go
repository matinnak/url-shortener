package shortener

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type recordingStore struct {
	mu      sync.Mutex
	batches [][]Click
	block   chan struct{} // when set, RecordClicks waits on it
}

func (s *recordingStore) RecordClicks(_ context.Context, clicks []Click) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches = append(s.batches, append([]Click(nil), clicks...))
	return nil
}

func (s *recordingStore) sizes() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int, len(s.batches))
	for i, b := range s.batches {
		out[i] = len(b)
	}
	return out
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestClickRecorderBatchesBySize(t *testing.T) {
	store := &recordingStore{}
	r := NewClickRecorder(store, ClickRecorderOptions{BatchSize: 3, FlushInterval: time.Hour, Logger: quiet})
	for i := 0; i < 7; i++ {
		r.Track(Click{LinkID: int64(i)})
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := store.sizes()
	if len(got) != 3 || got[0] != 3 || got[1] != 3 || got[2] != 1 {
		t.Fatalf("batch sizes = %v, want [3 3 1]", got)
	}
}

func TestClickRecorderFlushesOnInterval(t *testing.T) {
	store := &recordingStore{}
	r := NewClickRecorder(store, ClickRecorderOptions{BatchSize: 100, FlushInterval: 20 * time.Millisecond, Logger: quiet})
	defer r.Close(context.Background())

	r.Track(Click{LinkID: 1})
	deadline := time.Now().Add(2 * time.Second)
	for len(store.sizes()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("click was not flushed by the interval")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestClickRecorderDropsWhenFullAndAfterClose(t *testing.T) {
	store := &recordingStore{block: make(chan struct{})}
	r := NewClickRecorder(store, ClickRecorderOptions{BufferSize: 2, BatchSize: 1, FlushInterval: time.Hour, Logger: quiet})

	// The first click is taken by the writer (which then blocks), two fill the buffer.
	r.Track(Click{LinkID: 1})
	time.Sleep(20 * time.Millisecond)
	for i := 0; i < 5; i++ {
		r.Track(Click{LinkID: 2})
	}
	if r.Dropped() != 3 {
		t.Fatalf("dropped = %d, want 3", r.Dropped())
	}

	close(store.block)
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.Track(Click{LinkID: 3}) // must not panic after Close
	if r.Dropped() != 4 {
		t.Fatalf("dropped = %d, want 4", r.Dropped())
	}
	if got := store.sizes(); len(got) != 3 {
		t.Fatalf("stored batches = %v, want 3 single-click batches", got)
	}
}
