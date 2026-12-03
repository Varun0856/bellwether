package guard

import (
	"testing"
	"time"
)

var fpA = Fingerprint{Model: "gpt-4o", Input: 100, Output: 20}

func TestRepeatsCountUp(t *testing.T) {
	d := NewDetector(time.Minute, 10)
	for want := 1; want <= 5; want++ {
		if got := d.Observe("run1", fpA); got != want {
			t.Fatalf("call %d: got %d", want, got)
		}
	}
}

func TestDifferentFingerprintResetsStreak(t *testing.T) {
	d := NewDetector(time.Minute, 10)
	d.Observe("run1", fpA)
	d.Observe("run1", fpA)
	if got := d.Observe("run1", Fingerprint{Model: "gpt-4o", Input: 150, Output: 20}); got != 1 {
		t.Fatalf("a changed step must reset the streak, got %d", got)
	}
}

func TestKeysAreIndependent(t *testing.T) {
	d := NewDetector(time.Minute, 10)
	d.Observe("a", fpA)
	d.Observe("a", fpA)
	if got := d.Observe("b", fpA); got != 1 {
		t.Fatalf("other key affected: %d", got)
	}
}

func TestStreakExpiresAfterTTL(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d := newDetector(func() time.Time { return now }, time.Minute, 10)
	d.Observe("a", fpA)
	d.Observe("a", fpA)
	now = now.Add(2 * time.Minute)
	if got := d.Observe("a", fpA); got != 1 {
		t.Fatalf("an old streak must not carry over, got %d", got)
	}
}

func TestSweepRemovesIdleKeys(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d := newDetector(func() time.Time { return now }, time.Minute, 10)
	d.Observe("old", fpA)
	now = now.Add(2 * time.Minute)
	d.Observe("new", fpA) // triggers the sweep
	if _, ok := d.state["old"]; ok {
		t.Fatal("idle key should have been swept")
	}
}

func TestMemoryIsBounded(t *testing.T) {
	d := NewDetector(time.Hour, 2)
	d.Observe("a", fpA)
	d.Observe("b", fpA)
	d.Observe("c", fpA) // over capacity: not tracked
	if len(d.state) != 2 {
		t.Fatalf("tracked %d keys, want 2", len(d.state))
	}
	if got := d.Observe("c", fpA); got != 1 {
		t.Fatalf("untracked key must report 1, got %d", got)
	}
}

func TestReset(t *testing.T) {
	d := NewDetector(time.Minute, 10)
	d.Observe("a", fpA)
	d.Observe("a", fpA)
	d.Reset("a")
	if got := d.Observe("a", fpA); got != 1 {
		t.Fatalf("after Reset got %d", got)
	}
}
