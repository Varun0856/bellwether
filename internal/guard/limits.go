package guard

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// maxBudgetUSD rejects typos like 25000000 before they silently disable a cap.
const maxBudgetUSD = 1_000_000

// Limits holds the daily spend caps, in micro-USD. Zero means unlimited.
type Limits struct {
	defaultDaily int64
	perProject   map[string]int64
}

// ParseLimits builds Limits from the two config strings:
//
//	defaultUSD: "25"                  (empty = unlimited)
//	projects:   "myproject:50,dev:5"  (name:usd pairs, comma separated)
func ParseLimits(defaultUSD, projects string) (*Limits, error) {
	l := &Limits{perProject: map[string]int64{}}

	if strings.TrimSpace(defaultUSD) != "" {
		micros, err := parseUSD(defaultUSD)
		if err != nil {
			return nil, fmt.Errorf("default budget: %w", err)
		}
		l.defaultDaily = micros
	}

	for _, part := range strings.Split(projects, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, usd, found := strings.Cut(part, ":")
		name = strings.TrimSpace(name)
		if !found || name == "" {
			return nil, fmt.Errorf("project budget %q must look like name:usd", part)
		}
		micros, err := parseUSD(usd)
		if err != nil {
			return nil, fmt.Errorf("project %q budget: %w", name, err)
		}
		l.perProject[name] = micros
	}
	return l, nil
}

// DailyBudget returns the cap for a project in micro-USD (0 = unlimited).
// A project-specific value wins over the default, even when it is 0.
func (l *Limits) DailyBudget(project string) int64 {
	if v, ok := l.perProject[project]; ok {
		return v
	}
	return l.defaultDaily
}

// Projects lists the project names that have their own budget, sorted.
func (l *Limits) Projects() []string {
	names := make([]string, 0, len(l.perProject))
	for name := range l.perProject {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// parseUSD converts "12.5" into 12_500_000 micro-USD.
func parseUSD(s string) (int64, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", s)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is not a finite number", s)
	}
	if f < 0 {
		return 0, fmt.Errorf("%q must not be negative", s)
	}
	if f > maxBudgetUSD {
		return 0, fmt.Errorf("%q is above the sanity limit of %d USD", s, maxBudgetUSD)
	}
	return int64(math.Round(f * 1_000_000)), nil
}
