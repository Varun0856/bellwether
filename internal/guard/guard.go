package guard

import (
	"fmt"
	"sync"
	"time"
)

// Reason says why a call was blocked or an incident was raised.
type Reason string

const (
	ReasonBudget Reason = "budget_exceeded"
	ReasonLoop   Reason = "loop_detected"
	// ReasonConcurrency is a refusal only: it never raises an incident.
	ReasonConcurrency Reason = "concurrency_limit"
)

// Decision is the answer to "may this call go ahead?".
type Decision struct {
	Allowed    bool
	Reason     Reason        // set when Allowed is false
	RetryAfter time.Duration // when the block is expected to lift
}

// Incident describes something that just went wrong. It carries no prompt
// content, only counts and names, so it is safe to log and send to Slack.
type Incident struct {
	Reason  Reason
	Project string
	Key     string
	Detail  string
	Time    time.Time
}

// Options configures a Guard.
type Options struct {
	Limits *Limits
	// LoopThreshold is how many identical calls in a row trip the breaker.
	// Zero disables loop detection.
	LoopThreshold int
	// Cooldown is how long a tripped run stays blocked.
	Cooldown time.Duration
	// MaxConcurrent is how many calls one project may have in flight at once.
	// Zero means no cap.
	MaxConcurrent int
}

// RunKey identifies what the detector and breaker track: one run when the
// agent sends a run id, otherwise the whole project.
func RunKey(project, runID string) string {
	if runID == "" {
		return project
	}
	return project + "/" + runID
}

// Guard decides whether calls may proceed. Everything is in memory.
type Guard struct {
	now       func() time.Time
	limits    *Limits
	ledger    *Ledger
	detector  *Detector // streak of identical usage
	requests  *Detector // streak of identical request bodies
	threshold int
	cooldown  time.Duration
	slots     *slots // nil when there is no concurrency cap

	mu      sync.Mutex // protects tripped
	tripped map[string]time.Time
}

const maxTripped = 10_000

// New returns a Guard using the real clock.
func New(o Options) *Guard { return newGuard(o, time.Now) }

func newGuard(o Options, now func() time.Time) *Guard {
	if o.Limits == nil {
		o.Limits = &Limits{perProject: map[string]int64{}}
	}
	if o.Cooldown <= 0 {
		o.Cooldown = 5 * time.Minute
	}
	var sl *slots
	if o.MaxConcurrent > 0 {
		sl = newSlots(o.MaxConcurrent)
	}
	return &Guard{
		slots:     sl,
		now:       now,
		limits:    o.Limits,
		ledger:    newLedger(now),
		detector:  newDetector(now, 10*time.Minute, 10_000),
		requests:  newDetector(now, 10*time.Minute, 10_000),
		threshold: o.LoopThreshold,
		cooldown:  o.Cooldown,
		tripped:   map[string]time.Time{},
	}
}

// Check runs before a call is forwarded. It must stay fast: no I/O.
func (g *Guard) Check(project, key string) Decision {
	now := g.now()

	if limit := g.limits.DailyBudget(project); limit > 0 && g.ledger.Spent(project) >= limit {
		midnight := startOfDay(now).Add(24 * time.Hour)
		return Decision{Reason: ReasonBudget, RetryAfter: midnight.Sub(now)}
	}

	g.mu.Lock()
	until, isTripped := g.tripped[key]
	if isTripped && !now.Before(until) {
		delete(g.tripped, key) // cooldown over
		isTripped = false
	}
	g.mu.Unlock()
	if isTripped {
		return Decision{Reason: ReasonLoop, RetryAfter: until.Sub(now)}
	}

	return Decision{Allowed: true}
}

// Record runs after a call finishes. It updates spend and loop state and
// returns any incidents that this call caused (usually none).
func (g *Guard) Record(project, key string, costMicros int64, fp Fingerprint) []Incident {
	var out []Incident
	now := g.now()

	if costMicros > 0 {
		after := g.ledger.Add(project, costMicros)
		before := after - costMicros
		// Report only the call that crosses the line, so the alert fires once.
		if limit := g.limits.DailyBudget(project); limit > 0 && before < limit && after >= limit {
			out = append(out, Incident{
				Reason:  ReasonBudget,
				Project: project,
				Key:     key,
				Detail:  fmt.Sprintf("spent $%.2f of the $%.2f daily budget", usd(after), usd(limit)),
				Time:    now,
			})
		}
	}

	if g.threshold > 0 {
		// Two streaks: the same usage numbers, and the very same request. A
		// model's reply length varies, so a stuck agent repeating one prompt
		// would never repeat its usage; the request streak catches that.
		usageN := g.detector.Observe(key, Fingerprint{Model: fp.Model, Input: fp.Input, Output: fp.Output})
		requestN := 0
		if fp.Request != 0 {
			requestN = g.requests.Observe(key, Fingerprint{Model: fp.Model, Request: fp.Request})
		}
		if usageN >= g.threshold || requestN >= g.threshold {
			what, n := "identical calls", usageN
			if requestN > usageN {
				what, n = "identical requests", requestN
			}
			g.trip(key, now)
			g.detector.Reset(key)
			g.requests.Reset(key)
			out = append(out, Incident{
				Reason:  ReasonLoop,
				Project: project,
				Key:     key,
				Detail:  fmt.Sprintf("%d %s in a row (%s); blocked for %s", n, what, fp.Model, g.cooldown),
				Time:    now,
			})
		}
	}
	return out
}

// trip opens the breaker for a key. If the table is full of live trips it
// does nothing: failing open is safer than growing without bound.
func (g *Guard) trip(key string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.tripped) >= maxTripped {
		for k, until := range g.tripped {
			if !now.Before(until) {
				delete(g.tripped, k)
			}
		}
		if len(g.tripped) >= maxTripped {
			return
		}
	}
	g.tripped[key] = now.Add(g.cooldown)
}

func usd(micros int64) float64 { return float64(micros) / 1_000_000 }
