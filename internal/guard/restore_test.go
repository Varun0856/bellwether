package guard

import (
	"testing"
	"time"
)

func TestRestoreBlocksProjectAlreadyOverBudget(t *testing.T) {
	g, _ := newTest(t, "1", 0) // $1 per day
	g.Restore(map[string]int64{"p": 1_200_000})

	if d := g.Check("p", "p"); d.Allowed || d.Reason != ReasonBudget {
		t.Fatalf("a project over budget before the restart must stay blocked: %+v", d)
	}
	if d := g.Check("other", "other"); !d.Allowed {
		t.Fatal("other projects must be unaffected")
	}
}

func TestRestoreThenCrossingRaisesExactlyOneIncident(t *testing.T) {
	g, _ := newTest(t, "1", 0)
	g.Restore(map[string]int64{"p": 900_000})

	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatal("under budget after restore must be allowed")
	}
	if inc := g.Record("p", "p", 200_000, Fingerprint{}); len(inc) != 1 || inc[0].Reason != ReasonBudget {
		t.Fatalf("crossing the line after a restore must alert once: %v", inc)
	}
	if inc := g.Record("p", "p", 200_000, Fingerprint{}); len(inc) != 0 {
		t.Fatalf("no repeat alert: %v", inc)
	}
}

func TestRestoreAddsToExistingSpend(t *testing.T) {
	g, _ := newTest(t, "", 0)
	g.Restore(map[string]int64{"p": 100})
	g.Restore(map[string]int64{"p": 50})
	if got := g.ledger.Spent("p"); got != 150 {
		t.Fatalf("spent = %d, want 150", got)
	}
}

func TestRestoreIgnoresNonPositive(t *testing.T) {
	g, _ := newTest(t, "", 0)
	g.Restore(map[string]int64{"a": 0, "b": -5})
	if g.ledger.Spent("a") != 0 || g.ledger.Spent("b") != 0 {
		t.Fatal("zero and negative amounts must be ignored")
	}
}

func TestTodayStart(t *testing.T) {
	g, c := newTest(t, "", 0)
	c.t = time.Date(2026, 12, 4, 13, 45, 0, 0, time.UTC)
	want := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	if got := g.TodayStart(); !got.Equal(want) {
		t.Fatalf("TodayStart = %s, want %s", got, want)
	}
}
