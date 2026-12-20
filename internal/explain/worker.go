// Package explain is the "Explain" half of Bellwether. When the guard raises
// an incident, a background worker saves it, reads the run's recorded calls,
// asks a model to write a short postmortem, stores it and posts it.
//
// It runs entirely off the request path. If it is slow, the database is down
// or the model is unavailable, agent traffic is not affected: the instant
// alert has already gone out, and the postmortem is simply skipped.
package explain

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/postmortem"
	"github.com/Varun0856/bellwether/internal/store"
)

// Store is the part of the database the worker needs. *store.Store satisfies it.
type Store interface {
	InsertIncident(ctx context.Context, inc store.Incident) (int64, error)
	RecentEvents(ctx context.Context, project, runID string, since time.Time, limit int) ([]events.Event, error)
	SetPostmortem(ctx context.Context, id int64, text string) error
}

// Author writes the postmortem text. *postmortem.Claude satisfies it.
type Author interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

// Options tunes the worker. Zero values get defaults.
type Options struct {
	// Delay is how long to wait after an incident before reading its events,
	// so the background writer has saved the run's last calls (default 5s).
	Delay time.Duration
	// Buffer is how many incidents may wait (default 50).
	Buffer int
	// EventLimit is the most recent events read per incident (default 500).
	EventLimit int
}

type job struct {
	inc guard.Incident
	at  time.Time
}

// Worker processes incidents one at a time in the background.
type Worker struct {
	st     Store
	author Author // nil: incidents are saved but no postmortem is written
	post   func(guard.Incident, string) bool
	log    *slog.Logger
	opts   Options

	ch   chan job
	quit chan struct{} // closed on Close, so waiting jobs do not delay shutdown
	wg   sync.WaitGroup
	once sync.Once
	mu   sync.RWMutex // guards done against send-on-closed-channel
	done bool

	processed   atomic.Int64
	postmortems atomic.Int64
	failed      atomic.Int64
	dropped     atomic.Int64
}

// New creates a worker. author and post may be nil.
func New(st Store, author Author, post func(guard.Incident, string) bool, opts Options, logger *slog.Logger) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.Delay < 0 {
		opts.Delay = 0
	} else if opts.Delay == 0 {
		opts.Delay = 5 * time.Second
	}
	if opts.Buffer < 1 {
		opts.Buffer = 50
	}
	if opts.EventLimit < 1 {
		opts.EventLimit = 500
	}
	return &Worker{
		st: st, author: author, post: post, log: logger, opts: opts,
		ch: make(chan job, opts.Buffer), quit: make(chan struct{}),
	}
}

// Start launches the background goroutine.
func (w *Worker) Start() {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		for j := range w.ch {
			w.process(j)
		}
	}()
}

// Submit queues an incident without ever blocking.
func (w *Worker) Submit(inc guard.Incident) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.done {
		w.dropped.Add(1)
		return false
	}
	select {
	case w.ch <- job{inc: inc, at: time.Now()}:
		return true
	default:
		w.dropped.Add(1)
		return false
	}
}

// Close stops accepting incidents and finishes what is queued, until ctx ends.
// Call it after the event writer has closed, so every event is already saved.
func (w *Worker) Close(ctx context.Context) {
	w.once.Do(func() {
		w.mu.Lock()
		w.done = true
		close(w.quit)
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

// Processed, Postmortems, Failed and Dropped report what the worker has done.
func (w *Worker) Processed() int64   { return w.processed.Load() }
func (w *Worker) Postmortems() int64 { return w.postmortems.Load() }
func (w *Worker) Failed() int64      { return w.failed.Load() }
func (w *Worker) Dropped() int64     { return w.dropped.Load() }

func (w *Worker) process(j job) {
	defer func() {
		if r := recover(); r != nil {
			w.failed.Add(1)
			w.log.Error("incident processing panicked", "panic", r)
		}
	}()

	if wait := w.opts.Delay - time.Since(j.at); wait > 0 {
		select {
		case <-time.After(wait):
		case <-w.quit:
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	inc := j.inc

	id, err := w.st.InsertIncident(ctx, store.Incident{
		Time: inc.Time, Project: inc.Project, RunKey: inc.Key,
		Reason: string(inc.Reason), Detail: inc.Detail,
	})
	if err != nil {
		w.log.Warn("incident not saved", "error", err.Error())
		id = 0 // still try to write and post the postmortem
	}
	w.processed.Add(1)

	// Heads-ups are saved and alerted, but there is nothing to explain.
	if inc.Reason == guard.ReasonBudgetWarning || inc.Reason == guard.ReasonUnpriced {
		return
	}
	if w.author == nil {
		return
	}
	text, err := w.write(ctx, inc)
	if err != nil {
		w.failed.Add(1)
		w.log.Warn("postmortem not written", "reason", string(inc.Reason), "error", err.Error())
		return
	}
	if id > 0 {
		if err := w.st.SetPostmortem(ctx, id, text); err != nil {
			w.log.Warn("postmortem not saved", "error", err.Error())
		}
	}
	w.postmortems.Add(1)
	if w.post != nil {
		w.post(inc, text)
	}
}

func (w *Worker) write(ctx context.Context, inc guard.Incident) (string, error) {
	runID, since := scope(inc)
	evs, err := w.st.RecentEvents(ctx, inc.Project, runID, since, w.opts.EventLimit)
	if err != nil {
		return "", err
	}
	if len(evs) == 0 {
		return "", errNoEvents
	}
	system, user := postmortem.BuildPrompt(postmortem.Input{
		Project: inc.Project,
		RunID:   runID,
		Reason:  string(inc.Reason),
		Detail:  inc.Detail,
		Time:    inc.Time,
		Summary: postmortem.Summarize(evs),
	})
	return w.author.Complete(ctx, system, user)
}

type noEvents struct{}

func (noEvents) Error() string { return "no recorded calls found for this incident" }

var errNoEvents error = noEvents{}

// scope decides which calls explain an incident. A loop belongs to one run,
// seen over the last hour. A budget incident is about the whole project's
// spending since the day began.
func scope(inc guard.Incident) (runID string, since time.Time) {
	switch inc.Reason {
	case guard.ReasonBudget:
		y, m, d := inc.Time.UTC().Date()
		return "", time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	default:
		runID = ""
		if rest, ok := strings.CutPrefix(inc.Key, inc.Project+"/"); ok {
			runID = rest
		}
		return runID, inc.Time.Add(-time.Hour)
	}
}
