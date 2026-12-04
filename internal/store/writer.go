package store

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
)

// Inserter is what the writer needs from the database. *Store implements it,
// and tests supply a fake. Implementations must not keep the slice after
// InsertEvents returns, because the writer reuses it.
type Inserter interface {
	InsertEvents(ctx context.Context, evs []events.Event) error
}

// WriterOptions tunes the background writer. Zero values get sensible defaults.
type WriterOptions struct {
	BatchSize  int           // events per INSERT (default 500, at most MaxBatch)
	FlushEvery time.Duration // flush a partial batch after this long (default 1s)
	Buffer     int           // events that may wait in memory (default 10000)
	Attempts   int           // tries per batch before giving it up (default 4)
	Backoff    time.Duration // first retry delay, doubling each time (default 500ms)
}

// Writer saves events to the database in the background. It implements
// events.Sink, and Write never blocks: if the database is slow or down and the
// buffer fills, events are dropped and counted, and traffic is unaffected.
type Writer struct {
	ins  Inserter
	log  *slog.Logger
	opts WriterOptions
	ch   chan events.Event

	wg   sync.WaitGroup
	once sync.Once
	mu   sync.RWMutex // guards done against send-on-closed-channel
	done bool

	written atomic.Int64
	failed  atomic.Int64 // lost because the database kept failing
	dropped atomic.Int64 // lost because the buffer was full
}

var _ events.Sink = (*Writer)(nil)

// NewWriter creates a writer. Call Start to begin saving.
func NewWriter(ins Inserter, opts WriterOptions, logger *slog.Logger) *Writer {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.BatchSize < 1 || opts.BatchSize > MaxBatch {
		opts.BatchSize = 500
	}
	if opts.FlushEvery <= 0 {
		opts.FlushEvery = time.Second
	}
	if opts.Buffer < 1 {
		opts.Buffer = 10000
	}
	if opts.Attempts < 1 {
		opts.Attempts = 4
	}
	if opts.Backoff <= 0 {
		opts.Backoff = 500 * time.Millisecond
	}
	return &Writer{ins: ins, log: logger, opts: opts, ch: make(chan events.Event, opts.Buffer)}
}

// Start launches the background goroutine.
func (w *Writer) Start() {
	w.wg.Add(1)
	go w.run()
}

// Write queues an event without ever blocking.
func (w *Writer) Write(ev events.Event) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.done {
		w.dropped.Add(1)
		return
	}
	select {
	case w.ch <- ev:
	default:
		w.dropped.Add(1)
	}
}

// Close stops accepting events and saves what is queued, until ctx ends.
// Call it after the event bus has drained, so nothing arrives afterwards.
func (w *Writer) Close(ctx context.Context) {
	w.once.Do(func() {
		w.mu.Lock()
		w.done = true
		close(w.ch)
		w.mu.Unlock()
	})
	finished := make(chan struct{})
	go func() { w.wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-ctx.Done():
	}
}

// Written, Failed and Dropped report how many events were saved or lost.
func (w *Writer) Written() int64 { return w.written.Load() }
func (w *Writer) Failed() int64  { return w.failed.Load() }
func (w *Writer) Dropped() int64 { return w.dropped.Load() }

func (w *Writer) run() {
	defer w.wg.Done()
	batch := make([]events.Event, 0, w.opts.BatchSize)
	ticker := time.NewTicker(w.opts.FlushEvery)
	defer ticker.Stop()

	for {
		select {
		case ev, ok := <-w.ch:
			if !ok { // closed: save the last partial batch and stop
				w.flush(batch)
				return
			}
			batch = append(batch, ev)
			if len(batch) >= w.opts.BatchSize {
				w.flush(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			if len(batch) > 0 {
				w.flush(batch)
				batch = batch[:0]
			}
		}
	}
}

// flush saves one batch, retrying with growing delays. After the last attempt
// the batch is given up and counted: holding it forever would let a long
// database outage use unbounded memory.
func (w *Writer) flush(batch []events.Event) {
	if len(batch) == 0 {
		return
	}
	var err error
	for attempt := 1; attempt <= w.opts.Attempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = w.ins.InsertEvents(ctx, batch)
		cancel()
		if err == nil {
			w.written.Add(int64(len(batch)))
			return
		}
		if attempt < w.opts.Attempts {
			time.Sleep(w.opts.Backoff << (attempt - 1))
		}
	}
	w.failed.Add(int64(len(batch)))
	w.log.Warn("events not saved to the database", "events", len(batch), "error", err.Error())
}
