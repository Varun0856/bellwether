package guard

import (
	"sync"
	"time"
)

// Fingerprint summarises a finished call without any content. Two calls with
// the same fingerprint are "the same step" for loop-detection purposes.
//
// Request is a hash of the request body (zero when unknown). It is not part of
// the usage comparison: the guard tracks "same usage" and "same request" as
// two separate streaks, because a real model's output length varies from run
// to run even when an agent is asking the very same question.
type Fingerprint struct {
	Model   string
	Input   int64
	Output  int64
	Request uint64
}

type entry struct {
	fp    Fingerprint
	count int
	last  time.Time
}

// Detector counts consecutive identical calls per key (a run, or a project).
// Memory is bounded: idle keys expire, and past maxKeys new keys go untracked
// instead of growing the map.
type Detector struct {
	mu        sync.Mutex
	now       func() time.Time
	ttl       time.Duration
	maxKeys   int
	state     map[string]*entry
	lastSweep time.Time
}

// NewDetector returns a detector that forgets a key after ttl of inactivity.
func NewDetector(ttl time.Duration, maxKeys int) *Detector {
	return newDetector(time.Now, ttl, maxKeys)
}

func newDetector(now func() time.Time, ttl time.Duration, maxKeys int) *Detector {
	return &Detector{
		now:       now,
		ttl:       ttl,
		maxKeys:   maxKeys,
		state:     map[string]*entry{},
		lastSweep: now(),
	}
}

// Observe records one finished call and returns how many times in a row this
// key has now produced the same fingerprint (1 means "not a repeat").
func (d *Detector) Observe(key string, fp Fingerprint) int {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	d.sweep(now)

	e, ok := d.state[key]
	switch {
	case !ok:
		if len(d.state) >= d.maxKeys {
			return 1 // at capacity: stay safe on memory, skip tracking
		}
		d.state[key] = &entry{fp: fp, count: 1, last: now}
		return 1
	case now.Sub(e.last) > d.ttl || e.fp != fp:
		// Stale or different step: the streak starts over.
		e.fp, e.count, e.last = fp, 1, now
	default:
		e.count++
		e.last = now
	}
	return e.count
}

// Reset forgets a key, for example after the circuit breaker has acted on it.
func (d *Detector) Reset(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.state, key)
}

// sweep removes expired keys, at most once per ttl. The caller must hold d.mu.
func (d *Detector) sweep(now time.Time) {
	if now.Sub(d.lastSweep) < d.ttl {
		return
	}
	d.lastSweep = now
	for k, e := range d.state {
		if now.Sub(e.last) > d.ttl {
			delete(d.state, k)
		}
	}
}
