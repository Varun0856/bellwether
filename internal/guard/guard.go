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
	// ReasonStateUnavailable is a refusal only: with BELLWETHER_BUDGET_FAIL_MODE=closed,
	// budgeted projects are refused until today's spend has been loaded.
	ReasonStateUnavailable Reason = "budget_state_unavailable"
	// ReasonBudgetWarning and ReasonUnpriced are heads-ups, not blocks: they
	// raise an incident (and an alert) but never refuse a call.
	ReasonBudgetWarning Reason = "budget_warning"
	ReasonUnpriced      Reason = "unpriced_model"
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
	// Observe turns the guard into a smoke alarm: every incident is still
	// detected and alerted, but no call is ever refused. Use it to tune
	// thresholds on real traffic before switching blocking on.
	Observe bool
	// WarnPercents are budget levels (1 to 99) that raise a heads-up alert
	// before the budget is reached, such as 50, 80, 90.
	WarnPercents []int
	// FailClosed refuses calls for budgeted projects until today's spend has
	// been loaded from the database (SpendKnown reports true). The default,
	// fail-open, lets them through, so a database outage after a restart cannot
	// stop your agents but budgets are under-counted until it recovers.
	FailClosed bool
	// SpendKnown reports whether today's spend has been loaded. Nil means yes.
	SpendKnown func() bool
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
	observe   bool
	warn      []int
	failClose bool
	known     func() bool

	umu      sync.Mutex // protects unpriced
	unpriced map[string]struct{}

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
		observe:   o.Observe,
		warn:      o.WarnPercents,
		failClose: o.FailClosed,
		known:     o.SpendKnown,
		unpriced:  map[string]struct{}{},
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

	limit := g.limits.DailyBudget(project)

	// Observe mode never refuses a call; the checks below only run to block.
	if limit > 0 && g.failClose && g.known != nil && !g.known() && !g.observe {
		return Decision{Reason: ReasonStateUnavailable, RetryAfter: 5 * time.Second}
	}
	if limit > 0 && g.ledger.Spent(project) >= limit && !g.observe {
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
	if isTripped && !g.observe {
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
		limit := g.limits.DailyBudget(project)
		if limit > 0 && before < limit && after >= limit {
			out = append(out, Incident{
				Reason:  ReasonBudget,
				Project: project,
				Key:     key,
				Detail:  fmt.Sprintf("spent $%.2f of the $%.2f daily budget", usd(after), usd(limit)) + g.note(),
				Time:    now,
			})
		} else if limit > 0 {
			// Heads-ups on the way up: each level fires once, on the call that crosses it.
			for _, pct := range g.warn {
				level := limit / 100 * int64(pct)
				if before < level && after >= level && after < limit {
					out = append(out, Incident{
						Reason:  ReasonBudgetWarning,
						Project: project,
						Key:     project,
						Detail:  fmt.Sprintf("spent $%.2f of the $%.2f daily budget (%d%% reached)", usd(after), usd(limit), pct),
						Time:    now,
					})
				}
			}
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
		if (usageN >= g.threshold || requestN >= g.threshold) && !g.tripActive(key, now) {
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
				Detail:  fmt.Sprintf("%d %s in a row (%s); blocked for %s", n, what, fp.Model, g.cooldown) + g.note(),
				Time:    now,
			})
		}
	}
	return out
}

// note is appended to incident details in observe mode, so nobody reads
// "blocked" and assumes the agent was actually stopped.
func (g *Guard) note() string {
	if g.observe {
		return " (observe mode: nothing was blocked)"
	}
	return ""
}

// tripActive reports whether a key is inside a loop cooldown right now.
func (g *Guard) tripActive(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.tripped[key]
	return ok && now.Before(until)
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
