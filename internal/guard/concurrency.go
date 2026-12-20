package guard

import (
	"sync"
	"sync/atomic"
	"time"
)

// retryConcurrent is what a caller is told to wait when a project is at its
// concurrency cap. Slots free up as soon as a call finishes, so it is short.
const retryConcurrent = time.Second

// slots counts the calls each project has in flight.
type slots struct {
	max int

	mu sync.Mutex
	n  map[string]int
}

func newSlots(max int) *slots { return &slots{max: max, n: map[string]int{}} }

func (s *slots) acquire(project string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n[project] >= s.max {
		return false
	}
	s.n[project]++
	return true
}

func (s *slots) release(project string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n[project] <= 1 {
		delete(s.n, project) // keeps the map the size of what is active right now
		return
	}
	s.n[project]--
}

func (s *slots) inFlight(project string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n[project]
}

// Begin reserves one in-flight slot for a project. When the project is at its
// cap the call is refused and no slot is held. Otherwise the caller must call
// the returned function exactly once when the call has fully finished, and
// calling it more than once is harmless. With no cap configured it never
// refuses.
//
// A budget is only charged when a call ends, so a long streaming call costs
// nothing until it finishes. Capping how many calls can be in flight at once
// bounds how far spend can run past a budget meanwhile: at most the cap times
// the cost of one call.
func (g *Guard) Begin(project string) (end func(), d Decision) {
	if g.slots == nil {
		return func() {}, Decision{Allowed: true}
	}
	if !g.slots.acquire(project) {
		if g.observe {
			return func() {}, Decision{Allowed: true} // alarm only: let it through, untracked
		}
		return func() {}, Decision{Reason: ReasonConcurrency, RetryAfter: retryConcurrent}
	}
	var done atomic.Bool
	return func() {
		if done.CompareAndSwap(false, true) {
			g.slots.release(project)
		}
	}, Decision{Allowed: true}
}

// InFlight reports how many calls a project has in flight right now.
func (g *Guard) InFlight(project string) int {
	if g.slots == nil {
		return 0
	}
	return g.slots.inFlight(project)
}

// projects lists the projects with calls in flight right now.
func (s *slots) projects() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.n))
	for p := range s.n {
		out = append(out, p)
	}
	return out
}
