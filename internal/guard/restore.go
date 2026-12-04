package guard

import "time"

// TodayStart is the moment the current budget day began (00:00 UTC). Use it to
// ask the database for "spend so far today", so the guard and the query always
// agree on what today means.
func (g *Guard) TodayStart() time.Time { return startOfDay(g.now()) }

// Restore adds spend that was recorded earlier today, for example loaded from
// the database after a restart. Call it once, before the gateway takes
// traffic. Amounts are added to whatever the ledger already holds. Restoring
// never raises an incident; a project that is already over budget is simply
// blocked by the next Check.
func (g *Guard) Restore(spent map[string]int64) { g.ledger.seed(spent) }

// seed adds amounts to today's totals. Zero and negative amounts are ignored.
func (l *Ledger) seed(spent map[string]int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollover()
	for project, micros := range spent {
		if micros > 0 {
			l.spent[project] += micros
		}
	}
}
