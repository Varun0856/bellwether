package guard

import (
	"strings"
	"testing"
	"time"
)

func guardWith(t *testing.T, budget string, o Options) (*Guard, *clock) {
	t.Helper()
	l, err := ParseLimits(budget, "")
	if err != nil {
		t.Fatal(err)
	}
	o.Limits = l
	c := &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
	if o.Cooldown == 0 {
		o.Cooldown = 5 * time.Minute
	}
	return newGuard(o, c.now), c
}

func TestObserveModeNeverBlocksButStillAlertsOnce(t *testing.T) {
	g, _ := guardWith(t, "1", Options{Observe: true, LoopThreshold: 3, MaxConcurrent: 1})

	// loop: incident is raised, but the run stays open, and only one incident per cooldown
	fp := Fingerprint{Model: "m", Input: 1, Output: 1}
	var loops int
	for i := 0; i < 12; i++ {
		for _, inc := range g.Record("p", "p/r", 0, fp) {
			if inc.Reason == ReasonLoop {
				loops++
				if !strings.Contains(inc.Detail, "observe mode") {
					t.Errorf("detail must say nothing was blocked: %q", inc.Detail)
				}
			}
		}
		if d := g.Check("p", "p/r"); !d.Allowed {
			t.Fatalf("observe mode blocked a looping run: %+v", d)
		}
	}
	if loops != 1 {
		t.Fatalf("want one loop incident during the cooldown, got %d", loops)
	}

	// budget: incident on crossing, calls still allowed
	inc := g.Record("p", "p/r2", 2_000_000, Fingerprint{Model: "x", Input: 5})
	if len(inc) == 0 || inc[0].Reason != ReasonBudget {
		t.Fatalf("budget incident expected: %+v", inc)
	}
	if d := g.Check("p", "p/r2"); !d.Allowed {
		t.Fatalf("observe mode blocked an over-budget project: %+v", d)
	}

	// concurrency: never refused
	end1, d1 := g.Begin("p")
	end2, d2 := g.Begin("p")
	defer end1()
	defer end2()
	if !d1.Allowed || !d2.Allowed {
		t.Fatal("observe mode refused a call over the concurrency cap")
	}
}

func TestEnforceModeStillBlocks(t *testing.T) {
	g, _ := guardWith(t, "1", Options{LoopThreshold: 2})
	g.Record("p", "p", 1_500_000, Fingerprint{Model: "m", Input: 1})
	if d := g.Check("p", "p"); d.Allowed || d.Reason != ReasonBudget {
		t.Fatalf("enforce mode must block: %+v", d)
	}
}

func TestBudgetWarningsFireOncePerLevelOnTheWayUp(t *testing.T) {
	g, _ := guardWith(t, "10", Options{WarnPercents: []int{50, 80, 90}})
	var got []string
	spend := func(micros int64) {
		for _, inc := range g.Record("p", "p", micros, Fingerprint{Model: "m", Input: micros}) {
			tail := ""
			if i := strings.LastIndex(inc.Detail, "("); i >= 0 {
				tail = inc.Detail[i:]
			}
			got = append(got, string(inc.Reason)+":"+tail)
		}
	}
	spend(4_000_000) // 40%: nothing
	spend(1_500_000) // 55%: crosses 50
	spend(1_000_000) // 65%: nothing new
	spend(2_000_000) // 85%: crosses 80
	spend(1_000_000) // 95%: crosses 90
	spend(1_000_000) // 105%: budget exceeded, not a warning
	want := []string{"budget_warning:(50% reached)", "budget_warning:(80% reached)", "budget_warning:(90% reached)"}
	if len(got) != 4 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || !strings.HasPrefix(got[3], "budget_exceeded:") {
		t.Fatalf("unexpected alerts: %v", got)
	}
}

func TestWarningsNeverBlock(t *testing.T) {
	g, _ := guardWith(t, "10", Options{WarnPercents: []int{80}})
	g.Record("p", "p", 8_500_000, Fingerprint{Model: "m", Input: 1})
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatalf("a warning level must not block: %+v", d)
	}
}

func TestFailClosedRefusesBudgetedProjectsUntilSpendIsLoaded(t *testing.T) {
	loaded := false
	g, _ := guardWith(t, "5", Options{FailClosed: true, SpendKnown: func() bool { return loaded }})
	if d := g.Check("p", "p"); d.Allowed || d.Reason != ReasonStateUnavailable || d.RetryAfter <= 0 {
		t.Fatalf("budgeted project must wait for spend to load: %+v", d)
	}
	loaded = true
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatalf("must open once spend is loaded: %+v", d)
	}
}

func TestFailOpenIsTheDefaultAndUnbudgetedProjectsAreNeverHeld(t *testing.T) {
	g, _ := guardWith(t, "5", Options{SpendKnown: func() bool { return false }})
	if d := g.Check("p", "p"); !d.Allowed {
		t.Fatalf("fail-open must let calls through: %+v", d)
	}
	g2, _ := guardWith(t, "", Options{FailClosed: true, SpendKnown: func() bool { return false }})
	if d := g2.Check("p", "p"); !d.Allowed {
		t.Fatalf("a project with no budget has nothing to wait for: %+v", d)
	}
}

func TestUnpricedModelAlertsOncePerModelAndIsBounded(t *testing.T) {
	g, _ := guardWith(t, "", Options{})
	if _, ok := g.NoteUnpriced("p", "new-model"); !ok {
		t.Fatal("first sighting must alert")
	}
	if _, ok := g.NoteUnpriced("p", "new-model"); ok {
		t.Fatal("second sighting must stay quiet")
	}
	if _, ok := g.NoteUnpriced("p", ""); ok {
		t.Fatal("an empty model name is not a model")
	}
	for i := 0; i < 500; i++ {
		g.NoteUnpriced("p", "m"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+string(rune('a'+i/26%26)))
	}
	if n := len(g.UnpricedModels()); n > maxUnpriced {
		t.Fatalf("remembered %d models, cap is %d", n, maxUnpriced)
	}
	if g.Mode() != "enforce" {
		t.Fatal("default mode is enforce")
	}
}
