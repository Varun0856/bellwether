package guard

import (
	"fmt"
	"sort"
)

// maxUnpriced bounds the set of remembered unpriced model names, so a client
// sending random model names cannot grow memory.
const maxUnpriced = 200

// Mode reports "observe" or "enforce".
func (g *Guard) Mode() string {
	if g.observe {
		return "observe"
	}
	return "enforce"
}

// NoteUnpriced records that a call used a model missing from the price table.
// It returns an incident the first time a model is seen, and false afterwards,
// so the alert fires once per model instead of once per call.
func (g *Guard) NoteUnpriced(project, model string) (Incident, bool) {
	if model == "" {
		return Incident{}, false
	}
	g.umu.Lock()
	defer g.umu.Unlock()
	if _, seen := g.unpriced[model]; seen || len(g.unpriced) >= maxUnpriced {
		return Incident{}, false
	}
	g.unpriced[model] = struct{}{}
	return Incident{
		Reason:  ReasonUnpriced,
		Project: project,
		Key:     project,
		Detail: fmt.Sprintf("model %q is not in the price table, so its cost is estimated high and budgets may "+
			"trip early. Add its price with BELLWETHER_PRICES_FILE.", model),
		Time: g.now(),
	}, true
}

// UnpricedModels lists the models seen without a price, sorted.
func (g *Guard) UnpricedModels() []string {
	g.umu.Lock()
	defer g.umu.Unlock()
	out := make([]string, 0, len(g.unpriced))
	for m := range g.unpriced {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}
