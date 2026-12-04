// Package pricing turns token counts into dollars.
//
// Bellwether computes cost itself from token counts, because providers do not
// return a cost with each response. The built-in table is only a seed: model
// prices change often, so operators can override or extend it with
// BELLWETHER_PRICES_FILE.
//
// A model with no price is never treated as free. Cost reports it as unknown,
// and Estimate prices it with a deliberately expensive fallback, so budgets
// still protect the customer. The estimate errs high: a budget may trip early,
// but it never lets spend through unnoticed.
package pricing

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"

	"github.com/Varun0856/bellwether/internal/usage"
)

// FallbackKey is the name of the fallback entry in a prices file.
const FallbackKey = "_fallback"

// Price is USD per one million tokens.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// Table maps model-name prefixes to prices. The longest matching prefix wins.
type Table struct {
	prices   map[string]Price
	keys     []string // sorted longest first
	fallback Price
}

// Default returns the seed table.
func Default() *Table {
	t := &Table{
		prices: map[string]Price{
			"gpt-4o":            {Input: 2.5, Output: 10, CacheRead: 1.25},
			"gpt-4o-mini":       {Input: 0.15, Output: 0.6, CacheRead: 0.075},
			"gpt-4.1":           {Input: 2, Output: 8, CacheRead: 0.5},
			"gpt-4.1-mini":      {Input: 0.4, Output: 1.6, CacheRead: 0.1},
			"claude-3-5-sonnet": {Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
			"claude-3-5-haiku":  {Input: 0.8, Output: 4, CacheRead: 0.08, CacheWrite: 1},
			"claude-sonnet-4":   {Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
			"claude-opus-4":     {Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75},
		},
		// Priced like a top-tier model, so an unlisted model is over-counted
		// rather than ignored.
		fallback: Price{Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75},
	}
	t.reindex()
	return t
}

func (t *Table) reindex() {
	t.keys = t.keys[:0]
	for k := range t.prices {
		t.keys = append(t.keys, k)
	}
	sort.Slice(t.keys, func(i, j int) bool { return len(t.keys[i]) > len(t.keys[j]) })
}

// LoadOverrides merges a JSON file of {"model-prefix": {...Price}} into the
// table. The reserved key "_fallback" sets the price used for unlisted models.
func (t *Table) LoadOverrides(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read prices file: %w", err)
	}
	var m map[string]Price
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("parse prices file: %w", err)
	}
	for k, p := range m {
		if p.Input < 0 || p.Output < 0 || p.CacheRead < 0 || p.CacheWrite < 0 {
			return fmt.Errorf("prices file: negative price for %q", k)
		}
		if k == FallbackKey {
			t.fallback = p
			continue
		}
		t.prices[strings.ToLower(k)] = p
	}
	t.reindex()
	return nil
}

// Cost returns the exact cost in micro-dollars (1e-6 USD). ok is false when
// the model has no price or the call reported no usage.
func (t *Table) Cost(u usage.Usage) (micros int64, ok bool) {
	if !u.Known {
		return 0, false
	}
	model := strings.ToLower(u.Model)
	for _, k := range t.keys {
		if strings.HasPrefix(model, k) {
			return price(t.prices[k], u), true
		}
	}
	return 0, false
}

// Estimate returns the exact cost for a priced model, and the fallback
// estimate for any other model. exact says which one it is. ok is false only
// when the call reported no usage at all.
func (t *Table) Estimate(u usage.Usage) (micros int64, exact, ok bool) {
	if !u.Known {
		return 0, false, false
	}
	if m, found := t.Cost(u); found {
		return m, true, true
	}
	return price(t.fallback, u), false, true
}

// price applies a Price to token counts. USD per million tokens equals
// micro-USD per token.
func price(p Price, u usage.Usage) int64 {
	c := float64(u.Input)*p.Input + float64(u.Output)*p.Output +
		float64(u.CacheRead)*p.CacheRead + float64(u.CacheWrite)*p.CacheWrite
	return int64(math.Round(c))
}
