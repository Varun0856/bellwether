// Package postmortem turns a run's recorded calls into a short written
// postmortem. It only ever sees metadata (counts, timings, token totals,
// costs, model names, statuses and error labels), never prompts or outputs.
package postmortem

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
)

// Shape is what makes two calls "the same step": the model, the token counts
// and the HTTP status. A loop repeats one shape over and over.
type Shape struct {
	Model  string
	Input  int64
	Output int64
	Status int
}

func (s Shape) String() string {
	model := s.Model
	if model == "" {
		model = "unknown model"
	}
	return fmt.Sprintf("%s, %d input tokens, %d output tokens, HTTP %d", model, s.Input, s.Output, s.Status)
}

func (s Shape) key() string {
	return fmt.Sprintf("%s|%020d|%020d|%d", s.Model, s.Input, s.Output, s.Status)
}

// Summary is a compact, content-free description of a run.
type Summary struct {
	Calls        int
	BlockedCalls int // refused by Bellwether's own guard
	AbortedCalls int
	First, Last  time.Time

	CostMicros     int64
	EstimatedCalls int // calls priced with the fallback estimate

	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64

	Models     map[string]int
	Statuses   map[int]int
	ErrorTypes map[string]int

	PeakPerMinute int

	LongestStreak int // most identical calls in a row
	StreakShape   Shape

	MostCommonCount int // how often the most frequent shape occurred
	MostCommonShape Shape
}

// Summarize describes a set of events. Order does not matter.
func Summarize(evs []events.Event) Summary {
	s := Summary{Models: map[string]int{}, Statuses: map[int]int{}, ErrorTypes: map[string]int{}}
	if len(evs) == 0 {
		return s
	}
	sorted := append([]events.Event(nil), evs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Time.Before(sorted[j].Time) })

	s.Calls = len(sorted)
	s.First, s.Last = sorted[0].Time, sorted[len(sorted)-1].Time

	counts := map[string]int{}
	shapes := map[string]Shape{}
	var prev string
	streak := 0
	var times []time.Time

	for _, e := range sorted {
		s.Statuses[e.Status]++
		if e.ErrorType != "" {
			s.ErrorTypes[clean(e.ErrorType)]++
		}
		if e.Status == 429 && strings.HasPrefix(e.ErrorType, "bellwether_") {
			s.BlockedCalls++
			continue
		}
		if e.Aborted {
			s.AbortedCalls++
		}
		if e.Model != "" {
			s.Models[clean(e.Model)]++
		}
		s.CostMicros += e.CostMicros
		if e.UsageKnown && !e.CostKnown {
			s.EstimatedCalls++
		}
		s.InputTokens += e.Input
		s.OutputTokens += e.Output
		s.CacheReadTokens += e.CacheRead
		s.CacheWriteTokens += e.CacheWrite
		times = append(times, e.Time)

		shape := Shape{Model: clean(e.Model), Input: e.Input, Output: e.Output, Status: e.Status}
		k := shape.key()
		counts[k]++
		shapes[k] = shape
		if k == prev {
			streak++
		} else {
			streak = 1
		}
		prev = k
		if streak > s.LongestStreak {
			s.LongestStreak, s.StreakShape = streak, shape
		}
	}

	// Most common shape, with a stable tie-break so output is deterministic.
	best := ""
	for k, n := range counts {
		if n > s.MostCommonCount || (n == s.MostCommonCount && k < best) {
			s.MostCommonCount, best = n, k
		}
	}
	s.MostCommonShape = shapes[best]

	// Peak calls inside any 60-second window.
	j := 0
	for i := range times {
		for times[i].Sub(times[j]) >= time.Minute {
			j++
		}
		if n := i - j + 1; n > s.PeakPerMinute {
			s.PeakPerMinute = n
		}
	}
	return s
}

// Render describes the summary as plain text for the prompt. Output is
// deterministic.
func (s Summary) Render() string {
	if s.Calls == 0 {
		return "No calls were recorded."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Calls: %d over %s (%s to %s UTC)\n", s.Calls,
		s.Last.Sub(s.First).Round(time.Second), s.First.UTC().Format("15:04:05"), s.Last.UTC().Format("15:04:05"))
	fmt.Fprintf(&b, "Peak rate: %d calls within one minute\n", s.PeakPerMinute)
	fmt.Fprintf(&b, "Spend: %s", usd(s.CostMicros))
	if s.EstimatedCalls > 0 {
		fmt.Fprintf(&b, " (includes %d calls priced with a conservative estimate)", s.EstimatedCalls)
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "Tokens: %d input, %d output, %d cache-read, %d cache-write\n",
		s.InputTokens, s.OutputTokens, s.CacheReadTokens, s.CacheWriteTokens)
	if len(s.Models) > 0 {
		fmt.Fprintf(&b, "Models: %s\n", joinCounts(s.Models))
	}
	fmt.Fprintf(&b, "HTTP statuses: %s\n", joinStatuses(s.Statuses))
	if len(s.ErrorTypes) > 0 {
		fmt.Fprintf(&b, "Error types: %s\n", joinCounts(s.ErrorTypes))
	}
	if s.BlockedCalls > 0 {
		fmt.Fprintf(&b, "Calls refused by Bellwether's guard: %d\n", s.BlockedCalls)
	}
	if s.AbortedCalls > 0 {
		fmt.Fprintf(&b, "Calls that ended early: %d\n", s.AbortedCalls)
	}
	if s.LongestStreak > 0 {
		fmt.Fprintf(&b, "Longest streak of identical calls: %d in a row (%s)\n", s.LongestStreak, s.StreakShape)
		fmt.Fprintf(&b, "Most repeated call: %d of %d calls (%s)\n",
			s.MostCommonCount, s.Calls-s.BlockedCalls, s.MostCommonShape)
	}
	return b.String()
}

func usd(micros int64) string { return fmt.Sprintf("$%.4f", float64(micros)/1_000_000) }

func joinCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s x%d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

func joinStatuses(m map[int]int) string {
	codes := make([]int, 0, len(m))
	for c := range m {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	parts := make([]string, len(codes))
	for i, c := range codes {
		parts[i] = fmt.Sprintf("%d x%d", c, m[c])
	}
	return strings.Join(parts, ", ")
}

// clean keeps a label short and free of anything that could read as an
// instruction: letters, digits and a few separators only.
func clean(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 64 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == ':', r == '/':
			b.WriteRune(r)
		}
	}
	return b.String()
}
