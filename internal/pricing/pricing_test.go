package pricing

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Varun0856/bellwether/internal/usage"
)

func TestCostLongestPrefixWins(t *testing.T) {
	tbl := Default()
	mini, ok1 := tbl.Cost(usage.Usage{Model: "gpt-4o-mini-2024-07-18", Input: 1_000_000, Known: true})
	full, ok2 := tbl.Cost(usage.Usage{Model: "gpt-4o-2024-08-06", Input: 1_000_000, Known: true})
	if !ok1 || !ok2 {
		t.Fatal("both models should be priced")
	}
	if mini != 150_000 || full != 2_500_000 { // micro-USD for 1M input tokens
		t.Fatalf("mini=%d full=%d", mini, full)
	}
}

func TestCostIncludesAllTokenKinds(t *testing.T) {
	c, ok := Default().Cost(usage.Usage{Model: "claude-sonnet-4-20250514", Input: 1000, Output: 1000, CacheRead: 1000, CacheWrite: 1000, Known: true})
	want := int64(1000*3 + 1000*15 + 1000*0.3 + 1000*3.75)
	if !ok || c != want {
		t.Fatalf("cost = %d (ok=%v), want %d", c, ok, want)
	}
}

func TestUnknownModelAndUsage(t *testing.T) {
	if _, ok := Default().Cost(usage.Usage{Model: "mystery-model", Input: 5, Known: true}); ok {
		t.Error("unpriced model must report cost unknown, not guess")
	}
	if _, ok := Default().Cost(usage.Usage{Model: "gpt-4o"}); ok {
		t.Error("no usage must report cost unknown")
	}
}

func TestOverrides(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "p.json")
	os.WriteFile(f, []byte(`{"mystery-model":{"input":1,"output":2}}`), 0o600)
	tbl := Default()
	if err := tbl.LoadOverrides(f); err != nil {
		t.Fatal(err)
	}
	if c, ok := tbl.Cost(usage.Usage{Model: "mystery-model-1", Input: 10, Output: 10, Known: true}); !ok || c != 30 {
		t.Fatalf("override not applied: %d %v", c, ok)
	}
	os.WriteFile(f, []byte(`{"x":{"input":-1}}`), 0o600)
	if err := tbl.LoadOverrides(f); err == nil {
		t.Error("negative prices must be rejected")
	}
}

func TestEstimateUsesExactPriceWhenKnown(t *testing.T) {
	m, exact, ok := Default().Estimate(usage.Usage{Model: "gpt-4o-mini", Input: 1_000_000, Known: true})
	if !ok || !exact || m != 150_000 {
		t.Fatalf("micros=%d exact=%v ok=%v", m, exact, ok)
	}
}

func TestEstimateFallsBackConservativelyForUnknownModels(t *testing.T) {
	u := usage.Usage{Model: "brand-new-model", Input: 1000, Output: 1000, Known: true}
	m, exact, ok := Default().Estimate(u)
	if !ok || exact {
		t.Fatalf("exact=%v ok=%v, want an inexact estimate", exact, ok)
	}
	if m != 1000*15+1000*75 {
		t.Fatalf("fallback estimate = %d", m)
	}
	// The fallback must never be cheaper than the dearest seeded model.
	opus, _ := Default().Cost(usage.Usage{Model: "claude-opus-4", Input: 1000, Output: 1000, Known: true})
	if m < opus {
		t.Fatalf("fallback %d is cheaper than claude-opus-4 %d", m, opus)
	}
}

func TestEstimateNoUsage(t *testing.T) {
	if _, _, ok := Default().Estimate(usage.Usage{Model: "gpt-4o"}); ok {
		t.Fatal("no usage must report ok=false")
	}
}

func TestFallbackOverride(t *testing.T) {
	f := filepath.Join(t.TempDir(), "p.json")
	os.WriteFile(f, []byte(`{"_fallback":{"input":1,"output":2}}`), 0o600)
	tbl := Default()
	if err := tbl.LoadOverrides(f); err != nil {
		t.Fatal(err)
	}
	if m, exact, _ := tbl.Estimate(usage.Usage{Model: "unlisted", Input: 10, Output: 10, Known: true}); exact || m != 30 {
		t.Fatalf("override not applied: %d exact=%v", m, exact)
	}
	if _, ok := tbl.Cost(usage.Usage{Model: "_fallback", Input: 1, Known: true}); ok {
		t.Fatal("_fallback must not become a model price")
	}
}
