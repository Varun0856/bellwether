// Package dbwatch keeps Bellwether's database link healthy without ever
// blocking traffic. The gateway starts even when Postgres is down; this
// package keeps trying in the background, and once the database answers it
// applies migrations and restores today's spend into the guard.
package dbwatch

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Database is what the watcher needs. *store.Store satisfies it.
type Database interface {
	Ping(ctx context.Context) error
	Migrate(ctx context.Context) error
	SpendBetween(ctx context.Context, from, until time.Time) (map[string]int64, error)
}

// Budget is the guard's side. *guard.Guard satisfies it.
type Budget interface {
	TodayStart() time.Time
	Restore(spent map[string]int64)
}

// Options configures a Watcher.
type Options struct {
	// Started is when this process began taking traffic. Only spend recorded
	// before it is restored: later events are already counted in memory.
	Started time.Time
	// Healthy is how often to re-check a working database (default 15s).
	Healthy time.Duration
	// Retry and MaxRetry bound the delay between attempts while the database
	// is unavailable or not yet set up (defaults 2s and 30s; it doubles).
	Retry, MaxRetry time.Duration
	Logger          *slog.Logger
}

type state int32

const (
	unknown state = iota
	up
	down
)

// Watcher checks the database, sets it up once, and reports whether it is up.
type Watcher struct {
	db  Database
	bud Budget
	opt Options

	state    atomic.Int32
	outages  atomic.Int64
	migrated atomic.Bool // set by Step; read from other goroutines through Ready
	restored atomic.Bool
}

// New returns a Watcher. Call Step once before taking traffic, then Run.
func New(db Database, bud Budget, opt Options) *Watcher {
	if opt.Healthy <= 0 {
		opt.Healthy = 15 * time.Second
	}
	if opt.Retry <= 0 {
		opt.Retry = 2 * time.Second
	}
	if opt.MaxRetry < opt.Retry {
		opt.MaxRetry = 30 * time.Second
		if opt.MaxRetry < opt.Retry {
			opt.MaxRetry = opt.Retry
		}
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	return &Watcher{db: db, bud: bud, opt: opt}
}

// Up reports whether the last check succeeded. It never blocks.
func (w *Watcher) Up() bool { return state(w.state.Load()) == up }

// Outages counts how many times the database went from working to failing.
func (w *Watcher) Outages() int64 { return w.outages.Load() }

// Restored reports whether today's spend has been loaded from the database.
func (w *Watcher) Restored() bool { return w.restored.Load() }

// Ready reports whether migrations ran and today's spend was restored.
func (w *Watcher) Ready() bool { return w.migrated.Load() && w.restored.Load() }

// Step does one round: ping, migrate once, restore spend once. Call it from
// one goroutine at a time (the first call before Run, then Run itself).
func (w *Watcher) Step(ctx context.Context) error {
	err := w.db.Ping(ctx)
	if err == nil && !w.migrated.Load() {
		if err = w.db.Migrate(ctx); err == nil {
			w.migrated.Store(true)
		}
	}
	if err == nil && !w.restored.Load() {
		spent, e := w.db.SpendBetween(ctx, w.bud.TodayStart(), w.opt.Started)
		if e != nil {
			err = e
		} else {
			w.bud.Restore(spent)
			w.restored.Store(true)
			w.opt.Logger.Info("restored today's spend", "projects", len(spent))
		}
	}
	w.report(err)
	return err
}

// report logs only changes, so a long outage is one warning and one recovery.
func (w *Watcher) report(err error) {
	prev := state(w.state.Load())
	if err != nil {
		if prev != down {
			if prev == up {
				w.outages.Add(1)
			}
			w.opt.Logger.Warn("database unavailable: calls still flow, history and new budgets wait", "error", err.Error())
		}
		w.state.Store(int32(down))
		return
	}
	if prev != up {
		w.opt.Logger.Info("database available")
	}
	w.state.Store(int32(up))
}

// Run keeps checking until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	delay := w.opt.Retry
	for {
		var wait time.Duration
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := w.Step(cctx)
		cancel()
		if err == nil && w.Ready() {
			delay, wait = w.opt.Retry, w.opt.Healthy
		} else {
			wait = delay
			if delay *= 2; delay > w.opt.MaxRetry {
				delay = w.opt.MaxRetry
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
