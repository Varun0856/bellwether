package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/pricing"
)

// varyingModel answers like a real model: the reply length differs every time.
func varyingModel(t *testing.T) *Gateway {
	t.Helper()
	var n atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"model":"gpt-4o-mini","usage":{"prompt_tokens":20,"completion_tokens":%d}}`, 5+n.Add(1))
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	return New(Options{
		Upstreams:    map[string]*url.URL{"openai": u},
		AuthDisabled: true,
		Prices:       pricing.Default(),
		Guard:        guard.New(guard.Options{LoopThreshold: 5}),
	})
}

func post(h http.Handler, body string) int {
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(body))
	r.Header.Set(RunHeader, "run-1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// This is what happened with a real local model: 12 identical calls, all 200,
// because the output token count differed each time.
func TestSamePromptRepeatedIsBlockedEvenThoughTheModelReplyLengthVaries(t *testing.T) {
	gw := varyingModel(t)
	blockedAt := 0
	for i := 1; i <= 12; i++ {
		if post(gw, `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"say hi"}]}`) == http.StatusTooManyRequests {
			blockedAt = i
			break
		}
	}
	if blockedAt != 6 { // five calls trip the breaker; the sixth is refused
		t.Fatalf("blocked at call %d, want 6", blockedAt)
	}
}

func TestDifferentPromptsAreNeverBlocked(t *testing.T) {
	gw := varyingModel(t)
	for i := 0; i < 30; i++ {
		body := fmt.Sprintf(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"question %d"}]}`, i)
		if c := post(gw, body); c != http.StatusOK {
			t.Fatalf("call %d: status %d", i, c)
		}
	}
}

func TestUnpricedModelRaisesOneIncidentNotOnePerCall(t *testing.T) {
	var raised []guard.Incident
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"brand-new-model","usage":{"prompt_tokens":10,"completion_tokens":10}}`)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	gw := New(Options{
		Upstreams:    map[string]*url.URL{"openai": u},
		AuthDisabled: true,
		Prices:       pricing.Default(),
		Guard:        guard.New(guard.Options{}),
		OnIncident:   func(i guard.Incident) { raised = append(raised, i) },
	})
	for i := 0; i < 5; i++ {
		post(gw, fmt.Sprintf(`{"model":"brand-new-model","n":%d}`, i))
	}
	if len(raised) != 1 || raised[0].Reason != guard.ReasonUnpriced || !strings.Contains(raised[0].Detail, "brand-new-model") {
		t.Fatalf("want exactly one unpriced incident, got %+v", raised)
	}
}

func TestFailClosedAnswersWithAHelpfulMessage(t *testing.T) {
	l, _ := guard.ParseLimits("5", "")
	grd := guard.New(guard.Options{Limits: l, FailClosed: true, SpendKnown: func() bool { return false }})
	gw := New(Options{AuthDisabled: true, Prices: pricing.Default(), Guard: grd,
		Upstreams: map[string]*url.URL{"openai": {Scheme: "http", Host: "127.0.0.1:1"}}})
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "bellwether_budget_state_unavailable") || w.Header().Get("Retry-After") == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
