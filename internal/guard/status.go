package guard

import (
	"sort"
	"strings"
)

// ProjectStatus is a point-in-time view of one project's guard state.
// It holds counts and names only.
type ProjectStatus struct {
	Project string
	// SpentMicros is today's spend (UTC day) as this instance has seen it.
	SpentMicros int64
	// BudgetMicros is the daily cap, 0 when there is none.
	BudgetMicros int64
	// BudgetExhausted is true while calls are being refused for budget.
	BudgetExhausted bool
	// InFlight is how many calls are running right now (0 without a cap).
	InFlight int
	// BlockedRuns is how many runs are in a loop-breaker cooldown.
	BlockedRuns int
}

// Status reports the guard's state. With a project name it returns exactly
// that project (even when idle); with "" it returns every project the guard
// knows about, sorted by name. It takes each lock briefly and does no I/O.
func (g *Guard) Status(project string) []ProjectStatus {
	now := g.now()

	blocked := map[string]int{}
	g.mu.Lock()
	for key, until := range g.tripped {
		if now.Before(until) {
			blocked[projectOf(key)]++
		}
	}
	g.mu.Unlock()

	names := map[string]bool{}
	if project != "" {
		names[project] = true
	} else {
		for _, p := range g.ledger.projects() {
			names[p] = true
		}
		for _, p := range g.limits.Projects() {
			names[p] = true
		}
		if g.slots != nil {
			for _, p := range g.slots.projects() {
				names[p] = true
			}
		}
		for p := range blocked {
			names[p] = true
		}
	}

	out := make([]ProjectStatus, 0, len(names))
	for p := range names {
		spent := g.ledger.Spent(p)
		budget := g.limits.DailyBudget(p)
		out = append(out, ProjectStatus{
			Project:         p,
			SpentMicros:     spent,
			BudgetMicros:    budget,
			BudgetExhausted: budget > 0 && spent >= budget,
			InFlight:        g.InFlight(p),
			BlockedRuns:     blocked[p],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out
}

// projectOf undoes RunKey: "project/run" -> "project".
func projectOf(key string) string {
	project, _, _ := strings.Cut(key, "/")
	return project
}
