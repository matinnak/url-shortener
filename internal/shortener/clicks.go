package shortener

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// ClickStore persists a batch of clicks.
type ClickStore interface {
	RecordClicks(ctx context.Context, clicks []Click) error
}

// ClickRecorderOptions tunes batching. Zero values fall back to defaults.
type ClickRecorderOptions struct {
	BufferSize    int           // queued clicks before new ones are dropped (default 10000)
	BatchSize     int           // clicks written per database round trip (default 100)
	FlushInterval time.Duration // max time a click waits before being written (default 1s)
	Logger        *slog.Logger
}

// ClickRecorder records clicks asynchronously so redirects never wait for
// the database. Clicks are buffered in a channel and written in batches by a
// single background goroutine.
type ClickRecorder struct {
	store   ClickStore
	opts    ClickRecorderOptions
	events  chan Click
	done    chan struct{}
	mu      sync.RWMutex
	closed  bool
	dropped atomic.Int64
}

// NewClickRecorder creates a recorder and starts its background writer.
func NewClickRecorder(store ClickStore, opts ClickRecorderOptions) *ClickRecorder {
	if opts.BufferSize <= 0 {
		opts.BufferSize = 10_000
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 100
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	r := &ClickRecorder{
		store:  store,
		opts:   opts,
		events: make(chan Click, opts.BufferSize),
		done:   make(chan struct{}),
	}
	go r.run()
	return r
}

// Track queues a click without blocking. If the buffer is full the click is
// dropped (and counted) rather than slowing down the redirect.
func (r *ClickRecorder) Track(click Click) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		r.dropped.Add(1)
		return
	}
	select {
	case r.events <- click:
	default:
		r.dropped.Add(1)
	}
}

// Dropped returns how many clicks were discarded because the buffer was full.
func (r *ClickRecorder) Dropped() int64 {
	return r.dropped.Load()
}

// Close stops accepting clicks and waits until every queued click is written
// or ctx expires.
func (r *ClickRecorder) Close(ctx context.Context) error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.events)
	}
	r.mu.Unlock()

	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *ClickRecorder) run() {
	defer close(r.done)

	ticker := time.NewTicker(r.opts.FlushInterval)
	defer ticker.Stop()

	batch := make([]Click, 0, r.opts.BatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.store.RecordClicks(ctx, batch); err != nil {
			r.opts.Logger.Error("record clicks", "count", len(batch), "error", err)
		}
		batch = batch[:0]
	}

	for {
		select {
		case click, ok := <-r.events:
			if !ok {
				flush()
				return
			}
			batch = append(batch, click)
			if len(batch) >= r.opts.BatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}
