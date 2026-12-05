package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/pricing"
)

// concUpstream answers only when release is closed, like a long streaming call.
func concUpstream(t *testing.T) (srv *httptest.Server, started chan struct{}, release chan struct{}) {
	t.Helper()
	started = make(chan struct{}, 10)
	release = make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"gpt-4o-mini","usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, started, release
}

func concGateway(t *testing.T, upstream string, max int) (*Gateway, *guard.Guard) {
	t.Helper()
	u, _ := url.Parse(upstream)
	grd := guard.New(guard.Options{MaxConcurrent: max})
	return New(Options{
		Upstreams:    map[string]*url.URL{"openai": u},
		AuthDisabled: true,
		Prices:       pricing.Default(),
		Guard:        grd,
	}), grd
}

func concPost(h http.Handler) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(`{}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestConcurrencyCapRefusesExtraCallsAndFreesSlots(t *testing.T) {
	srv, started, release := concUpstream(t)
	gw, grd := concGateway(t, srv.URL, 1)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- concPost(gw) }()
	<-started // the first call is now in flight, holding the only slot

	w := concPost(gw)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second call: status %d, want 429", w.Code)
	}
	if w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "bellwether_concurrency_limit") {
		t.Fatalf("missing retry hint or error type: %v %s", w.Header(), w.Body.String())
	}
	select {
	case <-started:
		t.Fatal("a refused call must never reach the provider")
	default:
	}

	close(release)
	select {
	case r := <-first:
		if r.Code != 200 {
			t.Fatalf("first call: status %d", r.Code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first call never finished")
	}
	if grd.InFlight("anonymous") != 0 {
		t.Fatal("slot must be freed once the call has finished")
	}
	if w := concPost(gw); w.Code != 200 {
		t.Fatalf("after the first call ended: status %d, want 200", w.Code)
	}
}

func TestSlotIsFreedWhenUpstreamFails(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused
	gw, grd := concGateway(t, url, 1)

	for i := 0; i < 3; i++ {
		if w := concPost(gw); w.Code != http.StatusBadGateway {
			t.Fatalf("call %d: status %d, want 502 (not 429: the slot must have been freed)", i, w.Code)
		}
	}
	if grd.InFlight("anonymous") != 0 {
		t.Fatal("slot leaked after upstream failures")
	}
}
