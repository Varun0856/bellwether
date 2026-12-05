package guard

import (
	"testing"
	"time"
)

func TestStatusShowsSpendBudgetAndBlocks(t *testing.T) {
	l, err := ParseLimits("", "a:1,b:5")
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
	g := newGuard(Options{Limits: l, LoopThreshold: 2, Cooldown: 5 * time.Minute, MaxConcurrent: 3}, c.now)

	g.Record("a", "a", 1_200_000, Fingerprint{}) // over a's $1 budget
	fp := Fingerprint{Model: "m"}
	g.Record("b", "b/run1", 10, fp)
	g.Record("b", "b/run1", 10, fp) // second identical call trips the breaker
	end, _ := g.Begin("b")
	defer end()

	got := g.Status("")
	if len(got) != 2 || got[0].Project != "a" || got[1].Project != "b" {
		t.Fatalf("want projects a and b sorted, got %+v", got)
	}
	a, b := got[0], got[1]
	if a.SpentMicros != 1_200_000 || a.BudgetMicros != 1_000_000 || !a.BudgetExhausted {
		t.Errorf("a = %+v", a)
	}
	if b.BudgetExhausted || b.BudgetMicros != 5_000_000 || b.BlockedRuns != 1 || b.InFlight != 1 {
		t.Errorf("b = %+v", b)
	}

	c.t = c.t.Add(6 * time.Minute) // cooldown over
	if g.Status("b")[0].BlockedRuns != 0 {
		t.Error("an expired cooldown must not count as blocked")
	}
}

func TestStatusForOneProjectNeverLeaksOthers(t *testing.T) {
	g, _ := newTest(t, "", 0)
	g.Record("secret", "secret", 5, Fingerprint{})
	got := g.Status("mine")
	if len(got) != 1 || got[0].Project != "mine" || got[0].SpentMicros != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestStatusOfIdleGuardIsEmpty(t *testing.T) {
	g, _ := newTest(t, "", 0)
	if got := g.Status(""); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}
