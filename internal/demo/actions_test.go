package demo

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeGateway answers 200 until it has seen `after` calls, then 429.
func fakeGateway(after int64) *httptest.Server {
	var n atomic.Int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("X-Bellwether-Key"), "bw_live_0") || n.Add(1) > after {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
}

func press(t *testing.T, c *Controls, name, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/demo/action/"+name, nil)
	if key != "" {
		req.Header.Set("X-Bellwether-Key", key)
	}
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	return rec
}

func TestControlsNeedTheDemoKey(t *testing.T) {
	gw := fakeGateway(100)
	defer gw.Close()
	c := NewControls(gw.URL)
	for _, key := range []string{"", "bw_read_wrong", GatewayKey(ProjectSupport)} {
		if rec := press(t, c, "ok", key); rec.Code != http.StatusUnauthorized {
			t.Errorf("key %q: got %d, want 401", key, rec.Code)
		}
	}
	if rec := press(t, c, "ok", AllReadKey()); rec.Code != http.StatusOK {
		t.Errorf("right key: got %d: %s", rec.Code, rec.Body)
	}
}

func TestUnknownActionIsRejected(t *testing.T) {
	gw := fakeGateway(100)
	defer gw.Close()
	if rec := press(t, NewControls(gw.URL), "nope", AllReadKey()); rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", rec.Code)
	}
}

func TestLoopReportsTheCallThatWasBlocked(t *testing.T) {
	gw := fakeGateway(4)
	defer gw.Close()
	rec := press(t, NewControls(gw.URL), "loop", AllReadKey())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Call 5 was blocked") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestLoopFailsLoudlyWhenNothingIsBlocked(t *testing.T) {
	gw := fakeGateway(1000)
	defer gw.Close()
	if rec := press(t, NewControls(gw.URL), "loop", AllReadKey()); rec.Code != http.StatusBadRequest {
		t.Fatalf("a gateway that never blocks must be reported, got %d", rec.Code)
	}
}

func TestBadKeyStopsAtTheFirstRateLimit(t *testing.T) {
	gw := fakeGateway(1000) // 429 for keys starting bw_live_0, as the limiter would
	defer gw.Close()
	rec := press(t, NewControls(gw.URL), "badkey", AllReadKey())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "rate limited") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
