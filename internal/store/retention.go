package store

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// pruneBatch is how many rows one DELETE removes. Small batches keep each
// transaction short, so pruning never holds locks that slow the writer.
const pruneBatch = 5000

// PruneEvents deletes events older than before, a batch at a time, and returns
// how many it removed. It stops early if ctx ends.
func (s *Store) PruneEvents(ctx context.Context, before time.Time) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, `
			DELETE FROM events WHERE id IN (
				SELECT id FROM events WHERE time < $1 ORDER BY time LIMIT $2)`, before, pruneBatch)
		if err != nil {
			return total, fmt.Errorf("prune events: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
		if n < pruneBatch {
			return total, nil
		}
		select { // breathe between batches
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// PruneIncidents deletes incidents older than before and returns how many.
func (s *Store) PruneIncidents(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM incidents WHERE time < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("prune incidents: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// Pruner is what the retention job deletes through. *Store satisfies it.
type Pruner interface {
	PruneEvents(ctx context.Context, before time.Time) (int64, error)
	PruneIncidents(ctx context.Context, before time.Time) (int64, error)
}

// Retention periodically deletes old rows so the database does not grow
// forever. A zero period keeps that kind of row forever.
type Retention struct {
	DB        Pruner
	Events    time.Duration // keep events this long
	Incidents time.Duration // keep incidents this long
	Interval  time.Duration // how often to run (default 1 hour)
	Log       *slog.Logger
	Now       func() time.Time // for tests

	eventsDeleted    atomic.Int64
	incidentsDeleted atomic.Int64
	failures         atomic.Int64
}

// EventsDeleted, IncidentsDeleted and Failures are totals since startup.
func (r *Retention) EventsDeleted() int64    { return r.eventsDeleted.Load() }
func (r *Retention) IncidentsDeleted() int64 { return r.incidentsDeleted.Load() }
func (r *Retention) Failures() int64         { return r.failures.Load() }

// Once runs one pass. Errors are counted and logged, never fatal: the database
// being briefly unavailable just means the next pass catches up.
func (r *Retention) Once(ctx context.Context) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	log := r.Log
	if log == nil {
		log = slog.Default()
	}
	if r.Events > 0 {
		n, err := r.DB.PruneEvents(ctx, now().Add(-r.Events))
		r.eventsDeleted.Add(n)
		if err != nil {
			r.failures.Add(1)
			log.Warn("retention: could not prune events", "error", err.Error())
		} else if n > 0 {
			log.Info("retention: deleted old events", "count", n)
		}
	}
	if r.Incidents > 0 {
		n, err := r.DB.PruneIncidents(ctx, now().Add(-r.Incidents))
		r.incidentsDeleted.Add(n)
		if err != nil {
			r.failures.Add(1)
			log.Warn("retention: could not prune incidents", "error", err.Error())
		} else if n > 0 {
			log.Info("retention: deleted old incidents", "count", n)
		}
	}
}

// Run prunes once now and then every Interval until ctx ends.
func (r *Retention) Run(ctx context.Context) {
	if r.Events <= 0 && r.Incidents <= 0 {
		return
	}
	interval := r.Interval
	if interval <= 0 {
		interval = time.Hour
	}
	r.Once(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Once(ctx)
		}
	}
}
