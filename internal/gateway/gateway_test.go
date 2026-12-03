package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/events"
	"github.com/Varun0856/bellwether/internal/pricing"
)

type sink struct {
	mu  sync.Mutex
	got []events.Event
}

func (s *sink) Write(e events.Event) { s.mu.Lock(); s.got = append(s.got, e); s.mu.Unlock() }

func (s *sink) wait(t *testing.T, n int) []events.Event {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if len(s.got) >= n {
			out := append([]events.Event(nil), s.got...)
			s.mu.Unlock()
			return out
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d events", n)
	return nil
}

type env struct {
	gw    *httptest.Server
	sink  *sink
	key   string
	bus   *events.Bus
	gateW *Gateway
}

func setup(t *testing.T, upstream http.Handler, authDisabled bool) *env {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)

	key, hash, _ := auth.Generate()
	keys, _ := auth.ParseKeys("proj:" + hash)
	s := &sink{}
	bus := events.NewBus(100, s)
	bus.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		bus.Close(ctx)
	})

	g := New(Options{
		Upstreams:    map[string]*url.URL{"openai": u, "anthropic": u},
		Auth:         auth.NewStore(keys),
		AuthDisabled: authDisabled,
		Prices:       pricing.Default(),
		Bus:          bus,
	})
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return &env{gw: srv, sink: s, key: key, bus: bus, gateW: g}
}

func (e *env) do(t *testing.T, method, path, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, e.gw.URL+path, strings.NewReader(body))
	if e.key != "" {
		req.Header.Set(KeyHeader, e.key)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestJSONPassthroughAndEvent(t *testing.T) {
	var gotAuth, gotKey, gotRun, gotPath, gotHost string
	e := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotKey, gotRun = r.Header.Get("Authorization"), r.Header.Get(KeyHeader), r.Header.Get(RunHeader)
		gotPath, gotHost = r.URL.RequestURI(), r.Host
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"gpt-4o-mini","usage":{"prompt_tokens":1000,"completion_tokens":500}}`)
	}), false)

	resp := e.do(t, "POST", "/openai/v1/chat/completions?x=1", `{"hi":1}`,
		map[string]string{"Authorization": "Bearer sk-customer", RunHeader: "run-42"})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != 200 || !strings.Contains(string(body), `"prompt_tokens":1000`) {
		t.Fatalf("response was altered: %d %s", resp.StatusCode, body)
	}
	if gotAuth != "Bearer sk-customer" {
		t.Errorf("provider key must pass through, got %q", gotAuth)
	}
	if gotKey != "" || gotRun != "" {
		t.Errorf("Bellwether headers must not reach the provider: %q %q", gotKey, gotRun)
	}
	if gotPath != "/v1/chat/completions?x=1" {
		t.Errorf("path/query = %q", gotPath)
	}
	if gotHost == e.gw.URL[7:] {
		t.Errorf("Host header should be the upstream's, got %q", gotHost)
	}

	ev := e.sink.wait(t, 1)[0]
	if ev.Project != "proj" || ev.Provider != "openai" || ev.Model != "gpt-4o-mini" ||
		ev.Input != 1000 || ev.Output != 500 || ev.RunID != "run-42" || ev.Status != 200 {
		t.Fatalf("unexpected event: %+v", ev)
	}
	// 1000*0.15 + 500*0.6 = 450 micro-USD
	if !ev.CostKnown || ev.CostMicros != 450 {
		t.Fatalf("cost = %d known=%v, want 450", ev.CostMicros, ev.CostKnown)
	}
	if resp.Header.Get("X-Bellwether-Call-Id") != ev.ID {
		t.Error("call id header should match the event id")
	}
}

func TestStreamingIsNotBuffered(t *testing.T) {
	release := make(chan struct{})
	e := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4\",\"usage\":{\"input_tokens\":10}}}\n\n")
		w.(http.Flusher).Flush()
		<-release // the first event must reach the client before this is released
		io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n")
	}), false)

	resp := e.do(t, "POST", "/anthropic/v1/messages", `{}`, nil)
	defer resp.Body.Close()

	buf := make([]byte, 64)
	got := make(chan string, 1)
	go func() { n, _ := resp.Body.Read(buf); got <- string(buf[:n]) }()
	select {
	case s := <-got:
		if !strings.Contains(s, "message_start") {
			t.Fatalf("unexpected first chunk %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first stream chunk was held back: gateway is buffering")
	}
	close(release)
	io.Copy(io.Discard, resp.Body)

	ev := e.sink.wait(t, 1)[0]
	if !ev.Stream || ev.Input != 10 || ev.Output != 7 || ev.Model != "claude-sonnet-4" || ev.Aborted {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestAuthRejected(t *testing.T) {
	called := false
	e := setup(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }), false)

	e.key = ""
	if resp := e.do(t, "POST", "/openai/v1/x", "", nil); resp.StatusCode != 401 {
		t.Fatalf("missing key: status %d", resp.StatusCode)
	}
	e.key = "bw_live_wrong"
	if resp := e.do(t, "POST", "/openai/v1/x", "", nil); resp.StatusCode != 401 {
		t.Fatalf("wrong key: status %d", resp.StatusCode)
	}
	if called {
		t.Fatal("unauthenticated requests must never reach the provider")
	}
}

func TestUnknownRoute(t *testing.T) {
	e := setup(t, http.NotFoundHandler(), true)
	e.key = ""
	for _, p := range []string{"/", "/nope/v1/x", "/169.254.169.254/latest"} {
		if resp := e.do(t, "GET", p, "", nil); resp.StatusCode != 404 {
			t.Errorf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}
}

func TestPathCannotEscapeUpstream(t *testing.T) {
	var gotPath string
	e := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotPath = r.URL.Path }), true)
	resp := e.do(t, "GET", "/openai/v1/../../admin", "", nil)
	resp.Body.Close()
	if gotPath != "/admin" {
		t.Fatalf("path = %q", gotPath)
	}
}

func TestUpstreamDownReturns502AndEvent(t *testing.T) {
	e := setup(t, http.NotFoundHandler(), true)
	// Point the gateway at a closed port by closing the only upstream.
	u, _ := url.Parse("http://127.0.0.1:1")
	g := New(Options{
		Upstreams:    map[string]*url.URL{"openai": u},
		AuthDisabled: true,
		Prices:       pricing.Default(),
		Bus:          e.bus,
	})
	srv := httptest.NewServer(g)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/openai/v1/x", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 502 || !strings.Contains(string(b), "bellwether_upstream_unreachable") {
		t.Fatalf("got %d %s", resp.StatusCode, b)
	}
	ev := e.sink.wait(t, 1)[0]
	if ev.Status != 502 || ev.ErrorType != "bellwether_upstream_unreachable" {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestUpstreamErrorTypeCaptured(t *testing.T) {
	e := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"your prompt text here"}}`)
	}), false)
	resp := e.do(t, "POST", "/anthropic/v1/messages", "{}", nil)
	resp.Body.Close()
	ev := e.sink.wait(t, 1)[0]
	if ev.Status != 429 || ev.ErrorType != "rate_limit_error" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if e.gateW.opts.Metrics.Value("bellwether_requests_total", "provider", "anthropic", "status_class", "4xx") != 1 {
		t.Error("request counter missing")
	}
}

func TestFullEventQueueDoesNotAffectTraffic(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"gpt-4o","usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	bus := events.NewBus(1) // never started: always full after one event
	g := New(Options{Upstreams: map[string]*url.URL{"openai": u}, AuthDisabled: true, Prices: pricing.Default(), Bus: bus})
	srv := httptest.NewServer(g)
	defer srv.Close()

	for i := 0; i < 20; i++ {
		resp, err := http.Post(srv.URL+"/openai/v1/x", "application/json", strings.NewReader("{}"))
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("request %d failed with a full queue: %v", i, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	deadline := time.Now().Add(time.Second)
	for bus.Dropped() < 19 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bus.Dropped() != 19 {
		t.Fatalf("dropped = %d, want 19", bus.Dropped())
	}
}

func TestClientAbortMidStreamRecordsPartial(t *testing.T) {
	e := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"model\":\"gpt-4o\",\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}), false)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.gw.URL+"/openai/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set(KeyHeader, e.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 128)
	resp.Body.Read(buf)
	cancel()
	resp.Body.Close()

	ev := e.sink.wait(t, 1)[0]
	if !ev.Aborted || ev.Input != 5 {
		t.Fatalf("aborted call should be recorded with partial usage: %+v", ev)
	}
}

func TestCleanRunID(t *testing.T) {
	if got := cleanRunID(" run<script>-1\n"); got != "runscript-1" {
		t.Fatalf("got %q", got)
	}
	if got := cleanRunID(strings.Repeat("a", 500)); len(got) != 128 {
		t.Fatalf("len = %d", len(got))
	}
}
