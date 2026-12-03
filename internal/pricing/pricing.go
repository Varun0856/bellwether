// Package pricing turns token counts into dollars.
// Bellwether computes cost itself from token counts, because providers do not return a cost with each resrponse.
// The built-in table is only a seed: model prices change often, so operators can override or extend it with BELLWETHER_PRICES_FILE.
// A model with no price is reported as "cost unknown" rather than guessed, and counted in a metric so it is noticed.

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

type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// Table maps model name prefixes to prices. The longest matching prefix wins.
type Table struct {
	prices map[string]Price
	keys   []string // sorted longest first
}

// Default returns the seed table
func Default() *Table {
	return newTable(map[string]Price{
		"gpt-4o":            {Input: 2.5, Output: 10, CacheRead: 1.25},
		"gpt-4o-mini":       {Input: 0.15, Output: 0.6, CacheRead: 0.075},
		"gpt-4.1":           {Input: 2, Output: 8, CacheRead: 0.1},
		"gpt-4.1-mini":      {Input: 0.4, Output: 1.6, CacheRead: 0.1},
		"claude-3-5-sonnet": {Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
		"claude-3-5-haiku":  {Input: 0.8, Output: 4, CacheRead: 0.08, CacheWrite: 1},
		"claude-sonnet-4":   {Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
		"claude-opus-4":     {Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75},
	})
}

func newTable(m map[string]Price) *Table {
	t := &Table{prices: m}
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

// LoadOverrides merges a JSON file of {"model-prefix": {...Price}} into the table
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
		t.prices[strings.ToLower(k)] = p
	}
	t.reindex()
	return nil
}

// Cost returns the cost in micro-dollars (1e-6 USD). ok is false when the model has no price or the call reported no usage
func (t *Table) Cost(u usage.Usage) (micros int64, ok bool) {
	if !u.Known {
		return 0, false
	}
	model := strings.ToLower(u.Model)
	for _, k := range t.keys {
		if strings.HasPrefix(model, k) {
			p := t.prices[k]
			// USD per million tokens equals micro-USD per token
			c := float64(u.Input)*p.Input + float64(u.Output)*p.Output + float64(u.CacheRead)*p.CacheRead + float64(u.CacheWrite)*p.CacheWrite
			return int64(math.Round(c)), true
		}
	}
	return 0, false
}
