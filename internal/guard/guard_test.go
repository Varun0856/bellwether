package guard

import (
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTest(t *testing.T, budgetUSD string, threshold int) (*Guard, *clock) {
	t.Helper()
	l, err := ParseLimits(budgetUSD, "")
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
	return newGuard(Options{Limits: l, LoopThreshold: threshold, Cooldown: 5 * time.Minute}, c.now), c
}

func TestBudgetBlocksOnceExceeded(t *testing.T) {
	g, _ := newTest(t, "1", 0) // $1 per day
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatal("fresh project must be allowed")
	}
	g.Record("p", "p", 600_000, Fingerprint{})
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatal("under budget must be allowed")
	}
	g.Record("p", "p", 600_000, Fingerprint{}) // total $1.20
	d := g.Check("p", "p")
	if d.Allowed || d.Reason != ReasonBudget {
		t.Fatalf("over budget must block: %+v", d)
	}
	if d.RetryAfter != 14*time.Hour { // 10:00 -> next UTC midnight
		t.Fatalf("RetryAfter = %s", d.RetryAfter)
	}
	if d := g.Check("other", "other"); !d.Allowed {
		t.Fatal("another project must be unaffected")
	}
}

func TestBudgetIncidentFiresOnce(t *testing.T) {
	g, _ := newTest(t, "1", 0)
	if inc := g.Record("p", "p", 900_000, Fingerprint{}); len(inc) != 0 {
		t.Fatalf("below the line: %v", inc)
	}
	if inc := g.Record("p", "p", 200_000, Fingerprint{}); len(inc) != 1 || inc[0].Reason != ReasonBudget {
		t.Fatalf("crossing call must raise one incident: %v", inc)
	}
	if inc := g.Record("p", "p", 200_000, Fingerprint{}); len(inc) != 0 {
		t.Fatalf("already over: must not alert again: %v", inc)
	}
}

func TestBudgetResetsNextDay(t *testing.T) {
	g, c := newTest(t, "1", 0)
	g.Record("p", "p", 2_000_000, Fingerprint{})
	c.t = c.t.Add(15 * time.Hour)
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatal("budget must reset after UTC midnight")
	}
}

func TestNoLimitNeverBlocks(t *testing.T) {
	g, _ := newTest(t, "", 0)
	g.Record("p", "p", 999_999_999_999, Fingerprint{})
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatal("no budget configured must never block")
	}
}

func TestLoopTripsAndCoolsDown(t *testing.T) {
	g, c := newTest(t, "", 3)
	fp := Fingerprint{Model: "gpt-4o", Input: 10, Output: 5}
	g.Record("p", "p/run1", 0, fp)
	g.Record("p", "p/run1", 0, fp)
	if d := g.Check("p", "p/run1"); !d.Allowed {
		t.Fatal("below threshold must be allowed")
	}
	inc := g.Record("p", "p/run1", 0, fp) // third identical call
	if len(inc) != 1 || inc[0].Reason != ReasonLoop {
		t.Fatalf("expected a loop incident: %v", inc)
	}
	if d := g.Check("p", "p/run1"); d.Allowed || d.Reason != ReasonLoop {
		t.Fatalf("tripped run must be blocked: %+v", d)
	}
	if d := g.Check("p", "p/run2"); !d.Allowed {
		t.Fatal("a different run must not be blocked")
	}
	c.t = c.t.Add(6 * time.Minute)
	if d := g.Check("p", "p/run1"); !d.Allowed {
		t.Fatal("breaker must close after the cooldown")
	}
}

func TestLoopDisabledWhenThresholdZero(t *testing.T) {
	g, _ := newTest(t, "", 0)
	fp := Fingerprint{Model: "m", Input: 1, Output: 1}
	for i := 0; i < 50; i++ {
		if inc := g.Record("p", "p", 0, fp); len(inc) != 0 {
			t.Fatal("no incidents expected")
		}
	}
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatal("must not block")
	}
}

func TestRunKey(t *testing.T) {
	if RunKey("p", "") != "p" || RunKey("p", "r1") != "p/r1" {
		t.Fatal("unexpected run keys")
	}
}

// A real model's reply length varies, so an agent stuck on one prompt never
// repeats its usage numbers. The same request over and over must still trip.
func TestLoopTripsOnIdenticalRequestsEvenWhenUsageVaries(t *testing.T) {
	g, _ := newTest(t, "", 4)
	var inc []Incident
	for i := 0; i < 4; i++ {
		inc = g.Record("p", "p/run1", 0, Fingerprint{Model: "m", Input: 20, Output: int64(5 + i), Request: 99})
	}
	if len(inc) != 1 || inc[0].Reason != ReasonLoop || !strings.Contains(inc[0].Detail, "identical requests") {
		t.Fatalf("want one loop incident about identical requests, got %+v", inc)
	}
	if d := g.Check("p", "p/run1"); d.Allowed {
		t.Fatal("the run must be blocked")
	}
}

func TestDifferentRequestsWithVaryingUsageDoNotTrip(t *testing.T) {
	g, _ := newTest(t, "", 3)
	for i := 0; i < 50; i++ {
		fp := Fingerprint{Model: "m", Input: 20, Output: int64(i), Request: uint64(1000 + i)}
		if inc := g.Record("p", "p/run1", 0, fp); len(inc) != 0 {
			t.Fatalf("call %d: unexpected incident %+v", i, inc)
		}
	}
}

func TestUnknownRequestHashNeverTrips(t *testing.T) {
	g, _ := newTest(t, "", 3)
	for i := 0; i < 20; i++ {
		fp := Fingerprint{Model: "m", Input: 20, Output: int64(i)} // Request 0 = unknown
		if inc := g.Record("p", "p/run1", 0, fp); len(inc) != 0 {
			t.Fatalf("unknown request hash must not count as a repeat: %+v", inc)
		}
	}
}
