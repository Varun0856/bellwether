package demo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/usage"
)

func post(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return w
}

func TestProviderIsDeterministic(t *testing.T) {
	p := Provider{Latency: time.Millisecond}
	a := post(t, p, openAIPath, `{"model":"gpt-4o-mini","x":1}`).Body.String()
	b := post(t, p, openAIPath, `{"model":"gpt-4o-mini","x":1}`).Body.String()
	c := post(t, p, openAIPath, `{"model":"gpt-4o-mini","x":2}`).Body.String()
	if a != b {
		t.Fatal("the same request must give the same numbers, or loops cannot be detected")
	}
	if a == c {
		t.Fatal("different requests should give different numbers")
	}
}

// The gateway reads usage with these parsers, so the fake provider is only
// useful if they understand it.
func TestProviderResponsesAreUnderstoodByTheUsageParser(t *testing.T) {
	p := Provider{Latency: time.Millisecond}
	cases := []struct {
		name     string
		path     string
		body     string
		provider usage.Provider
		model    string
		stream   bool
	}{
		{"openai", openAIPath, `{"model":"gpt-4o-mini","a":1}`, usage.OpenAI, "gpt-4o-mini", false},
		{"openai stream", openAIPath, `{"model":"gpt-4o-mini","stream":true,"a":2}`, usage.OpenAI, "gpt-4o-mini", true},
		{"anthropic", anthropicPath, `{"model":"claude-opus-4","a":3}`, usage.Anthropic, "claude-opus-4", false},
		{"anthropic stream", anthropicPath, `{"model":"claude-opus-4","stream":true,"a":4}`, usage.Anthropic, "claude-opus-4", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := post(t, p, tc.path, tc.body)
			if w.Code != 200 {
				t.Fatalf("status %d", w.Code)
			}
			wantIn, wantOut := tokens([]byte(tc.body))
			parser := usage.NewParser(tc.provider)
			if tc.stream {
				if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
					t.Fatalf("content type %q", w.Header().Get("Content-Type"))
				}
				usage.NewSSEFeeder(0, parser.Feed).Write(w.Body.Bytes())
			} else {
				parser.Feed(w.Body.Bytes())
			}
			u := parser.Result()
			if !u.Known || u.Model != tc.model || u.Input != int64(wantIn) || u.Output != int64(wantOut) {
				t.Fatalf("parsed %+v, want model %s in %d out %d", u, tc.model, wantIn, wantOut)
			}
		})
	}
}

func TestProviderRejectsGET(t *testing.T) {
	w := httptest.NewRecorder()
	Provider{}.ServeHTTP(w, httptest.NewRequest(http.MethodGet, openAIPath, nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status %d", w.Code)
	}
}

func TestDemoKeysAreValidAndDistinct(t *testing.T) {
	gw, err := auth.ParseKeys(KeysEnv())
	if err != nil || len(gw) != len(Projects) {
		t.Fatalf("gateway keys: %v %v", gw, err)
	}
	rd, err := auth.ParseKeys(ReadKeysEnv())
	if err != nil || len(rd) != len(Projects)+1 {
		t.Fatalf("read keys: %v %v", rd, err)
	}
	gws, rds := auth.NewStore(gw), auth.NewReadStore(rd)
	seen := map[string]bool{}
	for _, p := range Projects {
		if name, ok := gws.Authenticate(GatewayKey(p)); !ok || name != p {
			t.Errorf("gateway key for %s: %q %v", p, name, ok)
		}
		if name, ok := rds.Authenticate(ReadKey(p)); !ok || name != p {
			t.Errorf("read key for %s: %q %v", p, name, ok)
		}
		if _, ok := gws.Authenticate(ReadKey(p)); ok {
			t.Errorf("read key must not work on the gateway")
		}
		seen[GatewayKey(p)] = true
	}
	if len(seen) != len(Projects) {
		t.Fatal("each project needs its own key")
	}
	if name, ok := rds.Authenticate(AllReadKey()); !ok || name != auth.AllProjects {
		t.Errorf("all-projects read key: %q %v", name, ok)
	}

	if _, ok := gws.Authenticate(AllReadKey()); ok {
		t.Error("the all-projects read key must not work on the gateway")
	}
}

// recorder stands in for a gateway, and stops the scenario after limit calls.
type recorder struct {
	mu     sync.Mutex
	paths  []string
	keys   []string
	runs   []string
	bodies []string
	limit  int
	cancel context.CancelFunc
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.keys = append(r.keys, req.Header.Get("X-Bellwether-Key"))
	r.runs = append(r.runs, req.Header.Get("X-Bellwether-Run-Id"))
	r.bodies = append(r.bodies, string(body))
	if len(r.bodies) >= r.limit {
		r.cancel()
	}
	r.mu.Unlock()
	w.WriteHeader(200)
}

func runScenario(t *testing.T, limit int, f func(*agent, context.Context)) *recorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rec := &recorder{limit: limit, cancel: cancel}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	a := &agent{c: Config{GatewayURL: srv.URL, Pace: 0.0001}, client: srv.Client()}
	f(a, ctx)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.bodies) < limit {
		t.Fatalf("scenario stopped after %d calls, wanted %d", len(rec.bodies), limit)
	}
	return rec
}

func TestSupportAgentSendsVariedRequests(t *testing.T) {
	rec := runScenario(t, 20, (*agent).support)
	seen := map[string]bool{}
	for i, b := range rec.bodies {
		if seen[b] {
			t.Fatalf("a healthy agent must not repeat a request: %s", b)
		}
		seen[b] = true
		if rec.keys[i] != GatewayKey(ProjectSupport) || rec.runs[i] == "" {
			t.Fatalf("call %d: key %q run %q", i, rec.keys[i], rec.runs[i])
		}
	}
}

func TestResearchAgentRepeatsOneRequestInOneRun(t *testing.T) {
	rec := runScenario(t, 12, (*agent).research)
	for i := range rec.bodies {
		if rec.bodies[i] != rec.bodies[0] || rec.runs[i] != rec.runs[0] || rec.runs[i] == "" {
			t.Fatalf("call %d differs: the loop must repeat one request in one run", i)
		}
		if rec.keys[i] != GatewayKey(ProjectResearch) {
			t.Fatalf("wrong key on call %d", i)
		}
	}
	if len(rec.bodies) < 12 {
		t.Fatal("the loop must be longer than the demo's loop threshold of 5")
	}
}

func TestBudgetAgentUsesTheExpensiveModel(t *testing.T) {
	rec := runScenario(t, 8, (*agent).budget)
	for i, b := range rec.bodies {
		if !strings.Contains(b, "claude-opus-4") || rec.paths[i] != anthropicPath || rec.keys[i] != GatewayKey(ProjectBudget) {
			t.Fatalf("call %d: %s %s", i, rec.paths[i], b)
		}
	}
}

func TestRunStopsWhenContextEnds(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1) }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { Run(ctx, Config{GatewayURL: srv.URL, Pace: 0.01}); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop when its context ended")
	}
	if n.Load() == 0 {
		t.Fatal("expected some traffic")
	}
}
