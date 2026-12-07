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
