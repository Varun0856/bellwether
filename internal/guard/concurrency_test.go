package guard

import (
	"sync"
	"sync/atomic"
	"testing"
)

func cappedGuard(max int) *Guard { return New(Options{MaxConcurrent: max}) }

func TestNoCapNeverRefuses(t *testing.T) {
	g, _ := newTest(t, "", 0)
	for i := 0; i < 1000; i++ {
		if _, d := g.Begin("p"); !d.Allowed {
			t.Fatal("with no cap every call must be allowed")
		}
	}
	if g.InFlight("p") != 0 {
		t.Fatal("without a cap nothing is counted")
	}
}

func TestCapRefusesThenFreesUp(t *testing.T) {
	g := cappedGuard(2)
	end1, d1 := g.Begin("p")
	end2, d2 := g.Begin("p")
	if !d1.Allowed || !d2.Allowed || g.InFlight("p") != 2 {
		t.Fatalf("first two must fit: %v %v in flight %d", d1, d2, g.InFlight("p"))
	}

	_, d3 := g.Begin("p")
	if d3.Allowed || d3.Reason != ReasonConcurrency || d3.RetryAfter <= 0 {
		t.Fatalf("third must be refused with a retry hint: %+v", d3)
	}
	if g.InFlight("p") != 2 {
		t.Fatal("a refused call must not hold a slot")
	}

	end1()
	if _, d := g.Begin("p"); !d.Allowed {
		t.Fatal("a finished call must free its slot")
	}
	end2()
}

func TestEndIsIdempotent(t *testing.T) {
	g := cappedGuard(1)
	end, _ := g.Begin("p")
	end()
	end()
	end()
	// A buggy double release must not hand out extra slots.
	_, a := g.Begin("p")
	_, b := g.Begin("p")
	if !a.Allowed || b.Allowed {
		t.Fatalf("cap of 1 must still hold after repeated end(): first=%v second=%v", a.Allowed, b.Allowed)
	}
}

func TestProjectsDoNotShareSlots(t *testing.T) {
	g := cappedGuard(1)
	if _, d := g.Begin("a"); !d.Allowed {
		t.Fatal("a")
	}
	if _, d := g.Begin("b"); !d.Allowed {
		t.Fatal("one project's calls must not use up another's slots")
	}
	if _, d := g.Begin("a"); d.Allowed {
		t.Fatal("a is full")
	}
}

func TestSlotMapDoesNotGrow(t *testing.T) {
	g := cappedGuard(5)
	for i := 0; i < 1000; i++ {
		end, _ := g.Begin("project-" + string(rune('a'+i%26)))
		end()
	}
	g.slots.mu.Lock()
	n := len(g.slots.n)
	g.slots.mu.Unlock()
	if n != 0 {
		t.Fatalf("idle projects must not stay in the map, found %d", n)
	}
}

func TestNeverExceedsCapUnderLoad(t *testing.T) {
	const max = 7
	g := cappedGuard(max)
	var cur, peak, refused atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				end, d := g.Begin("p")
				if !d.Allowed {
					refused.Add(1)
					continue
				}
				n := cur.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				cur.Add(-1)
				end()
			}
		}()
	}
	wg.Wait()
	if peak.Load() > max {
		t.Fatalf("peak concurrency %d exceeded the cap %d", peak.Load(), max)
	}
	if g.InFlight("p") != 0 {
		t.Fatalf("slots leaked: %d still held", g.InFlight("p"))
	}
}

func TestOptionsEnableCap(t *testing.T) {
	g := New(Options{MaxConcurrent: 1})
	if _, d := g.Begin("p"); !d.Allowed {
		t.Fatal("first call must fit")
	}
	if _, d := g.Begin("p"); d.Allowed {
		t.Fatal("MaxConcurrent in Options must turn the cap on")
	}
	if _, d := New(Options{}).Begin("p"); !d.Allowed {
		t.Fatal("zero must mean no cap")
	}
}
