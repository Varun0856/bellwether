package gateway

import (
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
)

func okUpstream() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"gpt-4o-mini","usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
}

func status(t *testing.T, e *env, hdr map[string]string) (int, *http.Response) {
	t.Helper()
	resp := e.do(t, "POST", "/openai/v1/x", "{}", hdr)
	resp.Body.Close()
	return resp.StatusCode, resp
}

func TestWrongKeysAreLimitedButTheRightKeyIsNever(t *testing.T) {
	e := setup(t, okUpstream(), false)
	e.gateW.opts.AuthLimiter = auth.NewFailureLimiter(3, time.Minute)
	bad := map[string]string{KeyHeader: "bw_live_" + "0000000000000000000000000000000000000000"}

	for i := 1; i <= 3; i++ {
		if code, _ := status(t, e, bad); code != 401 {
			t.Fatalf("failure %d: status %d, want 401", i, code)
		}
	}
	code, resp := status(t, e, bad)
	if code != 429 {
		t.Fatalf("4th wrong key: status %d, want 429", code)
	}
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || secs < 1 || secs > 60 {
		t.Fatalf("Retry-After = %q", resp.Header.Get("Retry-After"))
	}
	if code, _ := status(t, e, nil); code != 200 {
		t.Fatalf("the correct key from the same address must still work, got %d", code)
	}
	if got := e.gateW.opts.Metrics.Value("bellwether_auth_failures_total"); got != 3 {
		t.Fatalf("auth failures counted = %v, want 3: limited requests are not counted again", got)
	}
	if e.gateW.opts.AuthLimiter.Limited() != 1 {
		t.Fatalf("limited = %d", e.gateW.opts.AuthLimiter.Limited())
	}
}

func TestLimitIsPerCallerWhenBehindAProxy(t *testing.T) {
	e := setup(t, okUpstream(), false)
	e.gateW.opts.AuthLimiter = auth.NewFailureLimiter(1, time.Minute)
	e.gateW.opts.ClientIPHeader = "X-Forwarded-For"
	badFrom := func(ip string) map[string]string {
		return map[string]string{KeyHeader: "bw_live_wrong", "X-Forwarded-For": ip}
	}
	status(t, e, badFrom("1.1.1.1"))
	if code, _ := status(t, e, badFrom("1.1.1.1")); code != 429 {
		t.Fatalf("repeat offender: %d, want 429", code)
	}
	if code, _ := status(t, e, badFrom("2.2.2.2")); code != 401 {
		t.Fatalf("a different caller behind the same proxy: %d, want 401", code)
	}
}

func TestNoLimiterMeansPlain401(t *testing.T) {
	e := setup(t, okUpstream(), false)
	bad := map[string]string{KeyHeader: "bw_live_wrong"}
	for i := 0; i < 50; i++ {
		if code, _ := status(t, e, bad); code != 401 {
			t.Fatalf("request %d: %d", i, code)
		}
	}
}
