// Package guard decides whether a call may proceed. It runs on the request
// path, so everything here is in memory and fast: no database, no network.
package guard

import (
	"sync"
	"time"
)

// Ledger tracks how much each project has spent today (UTC), in micro-USD.
// The day rolls over automatically at 00:00 UTC.
type Ledger struct {
	mu    sync.Mutex
	now   func() time.Time // injectable so tests can control the clock
	day   time.Time        // start of the day the totals belong to
	spent map[string]int64
}

// NewLedger returns a ledger using the real clock.
func NewLedger() *Ledger { return newLedger(time.Now) }

func newLedger(now func() time.Time) *Ledger {
	return &Ledger{now: now, day: startOfDay(now()), spent: map[string]int64{}}
}

func startOfDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// rollover clears the totals when a new UTC day has started.
// The caller must hold l.mu.
func (l *Ledger) rollover() {
	if today := startOfDay(l.now()); today.After(l.day) {
		l.day = today
		l.spent = map[string]int64{}
	}
}

// Add records spend for a project and returns the new total for today.
// Zero or negative amounts are ignored.
func (l *Ledger) Add(project string, micros int64) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollover()
	if micros > 0 {
		l.spent[project] += micros
	}
	return l.spent[project]
}

// Spent returns today's total for a project.
func (l *Ledger) Spent(project string) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollover()
	return l.spent[project]
}

// projects lists the projects that have spent anything today.
func (l *Ledger) projects() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollover()
	out := make([]string, 0, len(l.spent))
	for p := range l.spent {
		out = append(out, p)
	}
	return out
}
