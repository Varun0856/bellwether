package guard

import (
	"sync"
	"testing"
	"time"
)

func TestAddAccumulatesPerProject(t *testing.T) {
	l := NewLedger()
	l.Add("a", 100)
	l.Add("a", 50)
	l.Add("b", 7)
	if l.Spent("a") != 150 || l.Spent("b") != 7 || l.Spent("c") != 0 {
		t.Fatalf("a=%d b=%d c=%d", l.Spent("a"), l.Spent("b"), l.Spent("c"))
	}
}

func TestNonPositiveIgnored(t *testing.T) {
	l := NewLedger()
	l.Add("a", -5)
	l.Add("a", 0)
	if l.Spent("a") != 0 {
		t.Fatal("negative and zero amounts must be ignored")
	}
}

func TestResetsAtUTCMidnight(t *testing.T) {
	now := time.Date(2026, 12, 3, 23, 59, 0, 0, time.UTC)
	l := newLedger(func() time.Time { return now })
	l.Add("a", 500)
	if l.Spent("a") != 500 {
		t.Fatal("spend should count before midnight")
	}
	now = now.Add(2 * time.Minute) // now 00:01 on Dec 4
	if l.Spent("a") != 0 {
		t.Fatal("spend should reset after UTC midnight")
	}
}

func TestConcurrentAdds(t *testing.T) {
	l := NewLedger()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); l.Add("a", 1) }()
	}
	wg.Wait()
	if l.Spent("a") != 100 {
		t.Fatalf("lost updates: %d", l.Spent("a"))
	}
}
