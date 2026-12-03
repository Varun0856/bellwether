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
