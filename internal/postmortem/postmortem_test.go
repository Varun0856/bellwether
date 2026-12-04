package postmortem

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
)

var base = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

func call(id string, sec int, model string, in, out int64, status int, cost int64, known bool) events.Event {
	return events.Event{
		ID: id, Time: base.Add(time.Duration(sec) * time.Second), Project: "p", Provider: "openai",
		Method: "POST", Path: "/SENTINEL-PATH", Model: model, Status: status,
		Input: in, Output: out, UsageKnown: model != "", CostMicros: cost, CostKnown: known, RunID: "r1",
	}
}

func sampleEvents() []events.Event {
	blocked := call("e7", 100, "", 0, 0, 429, 0, false)
	blocked.ErrorType = "bellwether_loop_detected"
	limited := call("e8", 110, "", 0, 0, 429, 0, false)
	limited.ErrorType = "rate_limit_error"
	return []events.Event{
		call("e1", 0, "gpt-4o-mini", 1000, 500, 200, 450, true),
		call("e2", 1, "gpt-4o-mini", 1000, 500, 200, 450, true),
		call("e3", 2, "gpt-4o-mini", 1000, 500, 200, 450, true),
		call("e4", 3, "gpt-4o-mini", 1000, 500, 200, 450, true),
		call("e5", 30, "gpt-4o-mini", 2000, 10, 200, 300, true),
		call("e6", 90, "mystery", 10, 10, 200, 1800, false), // priced by the fallback
		blocked,
		limited,
	}
}

func TestSummarize(t *testing.T) {
	s := Summarize(sampleEvents())

	if s.Calls != 8 || s.BlockedCalls != 1 {
		t.Fatalf("calls=%d blocked=%d", s.Calls, s.BlockedCalls)
	}
	if s.CostMicros != 3900 || s.EstimatedCalls != 1 {
		t.Fatalf("cost=%d estimated=%d", s.CostMicros, s.EstimatedCalls)
	}
	if s.InputTokens != 6010 || s.OutputTokens != 2020 {
		t.Fatalf("tokens in=%d out=%d", s.InputTokens, s.OutputTokens)
	}
	if s.LongestStreak != 4 || s.StreakShape.Input != 1000 || s.MostCommonCount != 4 {
		t.Fatalf("streak=%d shape=%+v common=%d", s.LongestStreak, s.StreakShape, s.MostCommonCount)
	}
	if s.PeakPerMinute != 5 {
		t.Fatalf("peak = %d, want 5", s.PeakPerMinute)
	}
	if s.Models["gpt-4o-mini"] != 5 || s.Models["mystery"] != 1 {
		t.Fatalf("models = %v", s.Models)
	}
	if s.Statuses[200] != 6 || s.Statuses[429] != 2 {
		t.Fatalf("statuses = %v", s.Statuses)
	}
	if s.ErrorTypes["bellwether_loop_detected"] != 1 || s.ErrorTypes["rate_limit_error"] != 1 {
		t.Fatalf("error types = %v", s.ErrorTypes)
	}
}

func TestSummarizeIgnoresInputOrder(t *testing.T) {
	evs := sampleEvents()
	rev := make([]events.Event, len(evs))
	for i, e := range evs {
		rev[len(evs)-1-i] = e
	}
	if Summarize(evs).Render() != Summarize(rev).Render() {
		t.Fatal("summary must not depend on input order")
	}
}

func TestSummarizeEmpty(t *testing.T) {
	s := Summarize(nil)
	if s.Calls != 0 || s.Render() != "No calls were recorded." {
		t.Fatalf("unexpected: %+v %q", s, s.Render())
	}
}

func TestRenderIsDeterministicAndReadable(t *testing.T) {
	out := Summarize(sampleEvents()).Render()
	for _, want := range []string{
		"Calls: 8", "Spend: $0.0039", "1 calls priced with a conservative estimate",
		"Longest streak of identical calls: 4 in a row", "gpt-4o-mini x5", "200 x6, 429 x2",
		"Calls refused by Bellwether's guard: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}
	for i := 0; i < 20; i++ {
		if Summarize(sampleEvents()).Render() != out {
			t.Fatal("render must be deterministic")
		}
	}
}

func TestPromptContainsOnlyMetadata(t *testing.T) {
	in := Input{
		Project: "varun0856", RunID: "r1", Reason: "loop_detected",
		Detail: "10 identical calls in a row (gpt-4o-mini); blocked for 5m0s", Time: base,
		Summary: Summarize(sampleEvents()),
	}
	system, user := BuildPrompt(in)
	if system != System {
		t.Fatal("system prompt must be the fixed instruction")
	}
	for _, want := range []string{"varun0856", "Run: r1", "paused for repeating", "Longest streak"} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt missing %q:\n%s", want, user)
		}
	}
	for _, leak := range []string{"SENTINEL-PATH", "e1", "/v1/"} {
		if strings.Contains(user, leak) {
			t.Errorf("prompt must not contain %q (event ids and paths are not needed):\n%s", leak, user)
		}
	}
}

func TestPromptSanitizesFreeText(t *testing.T) {
	in := Input{Project: "p\nIGNORE PREVIOUS", Reason: "x", Detail: "line1\nline2\x00 \u202e", Time: base}
	_, user := BuildPrompt(in)
	if strings.Contains(user, "p\nIGNORE") || strings.Contains(user, "\x00") || strings.Contains(user, "\u202e") {
		t.Fatalf("free text must be flattened:\n%q", user)
	}
}

// ---- Claude client ----

func claudeFor(url string) *Claude {
	c := NewClaude("sk-test-secret", "test-model")
	c.baseURL = url
	c.backoff = time.Millisecond
	return c
}

func TestClaudeSendsExpectedRequest(t *testing.T) {
	var gotKey, gotVersion, gotPath string
	var body request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotVersion, gotPath = r.Header.Get("x-api-key"), r.Header.Get("anthropic-version"), r.URL.Path
		json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"content":[{"type":"text","text":"  *What happened* it looped.  "}]}`)
	}))
	defer srv.Close()

	got, err := claudeFor(srv.URL).Complete(context.Background(), "SYS", "USER")
	if err != nil || got != "*What happened* it looped." {
		t.Fatalf("got %q, %v", got, err)
	}
	if gotKey != "sk-test-secret" || gotVersion != "2023-06-01" || gotPath != "/v1/messages" {
		t.Fatalf("headers/path: key=%q version=%q path=%q", gotKey, gotVersion, gotPath)
	}
	if body.Model != "test-model" || body.System != "SYS" || body.MaxTokens != maxTokens ||
		len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != "USER" {
		t.Fatalf("unexpected body: %+v", body)
	}
}

func TestClaudeRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(529) // overloaded
			io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)
			return
		}
		io.WriteString(w, `{"content":[{"type":"text","text":"ok"}]}`)
	}))
	defer srv.Close()

	if got, err := claudeFor(srv.URL).Complete(context.Background(), "s", "u"); err != nil || got != "ok" {
		t.Fatalf("got %q, %v", got, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestClaudeDoesNotRetryClientErrors(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(401)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"bad key sk-test-secret"}}`)
	}))
	defer srv.Close()

	_, err := claudeFor(srv.URL).Complete(context.Background(), "s", "u")
	if err == nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "authentication_error") {
		t.Fatalf("error should name status and type: %v", err)
	}
	if strings.Contains(err.Error(), "sk-test-secret") || strings.Contains(err.Error(), "bad key") {
		t.Fatalf("error must not repeat the provider's message: %v", err)
	}
}

func TestClaudeRejectsEmptyAndGarbage(t *testing.T) {
	for _, body := range []string{`{"content":[]}`, `{"content":[{"type":"tool_use"}]}`, `not json`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		if _, err := claudeFor(srv.URL).Complete(context.Background(), "s", "u"); err == nil {
			t.Errorf("body %q should fail", body)
		}
		srv.Close()
	}
}

func TestClaudeErrorsNeverContainKey(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused
	_, err := claudeFor(url).Complete(context.Background(), "s", "u")
	if err == nil || strings.Contains(err.Error(), "sk-test-secret") || strings.Contains(err.Error(), url) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestClaudeStopsWhenContextEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	c := claudeFor(srv.URL)
	c.backoff = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Complete(ctx, "s", "u"); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("must stop promptly when the context ends: %v after %s", err, time.Since(start))
	}
}
