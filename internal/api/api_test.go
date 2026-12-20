package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/store"
)

type fakeStore struct {
	incidents  []store.Incident
	usage      []store.UsageDay
	err        error
	gotProject string
	gotLimit   int
	gotSince   time.Time
}

func (f *fakeStore) ListIncidents(ctx context.Context, project string, limit int) ([]store.Incident, error) {
	f.gotProject, f.gotLimit = project, limit
	return f.incidents, f.err
}

func (f *fakeStore) DailyUsage(ctx context.Context, project string, since time.Time) ([]store.UsageDay, error) {
	f.gotProject, f.gotSince = project, since
	return f.usage, f.err
}

const (
	key     = "bw_read_0123456789012345678901234567890123456789"
	liveKey = "bw_live_0123456789012345678901234567890123456789"
)

func setup(t *testing.T, st *fakeStore, mod func(*Options)) *Handler {
	t.Helper()
	opts := Options{
		Store: st,
		Auth:  auth.NewReadStore(map[string]string{auth.Hash(key): "myproject"}),
	}
	if mod != nil {
		mod(&opts)
	}
	h := New(opts)
	h.now = func() time.Time { return time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC) }
	return h
}

func get(h http.Handler, target, apiKey string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if apiKey != "" {
		r.Header.Set(KeyHeader, apiKey)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestRequiresKey(t *testing.T) {
	h := setup(t, &fakeStore{}, nil)
	for _, k := range []string{"", "bw_live_wrong", "not-a-key"} {
		for _, path := range []string{"/v1/incidents", "/v1/usage"} {
			if w := get(h, path, k); w.Code != 401 {
				t.Errorf("%s with key %q: status %d, want 401", path, k, w.Code)
			}
		}
	}
}

func TestGatewayKeysCannotReadTheAPI(t *testing.T) {
	// Even a gateway key whose hash is registered as a read key is refused,
	// because the read store only accepts the bw_read_ prefix.
	h := setup(t, &fakeStore{}, func(o *Options) {
		o.Auth = auth.NewReadStore(map[string]string{auth.Hash(liveKey): "myproject"})
	})
	if w := get(h, "/v1/incidents", liveKey); w.Code != 401 {
		t.Fatalf("a bw_live_ key must not read the API, got %d", w.Code)
	}
}

func TestKeyOnlySeesItsOwnProject(t *testing.T) {
	st := &fakeStore{}
	h := setup(t, st, nil)
	get(h, "/v1/incidents?project=someone-else", key)
	if st.gotProject != "myproject" {
		t.Fatalf("incidents queried for %q, want the key's own project", st.gotProject)
	}
	get(h, "/v1/usage?project=someone-else", key)
	if st.gotProject != "myproject" {
		t.Fatalf("usage queried for %q, want the key's own project", st.gotProject)
	}
}

func TestIncidentsJSON(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	st := &fakeStore{incidents: []store.Incident{
		{ID: 7, Time: at, Project: "myproject", RunKey: "myproject/r1", Reason: "loop_detected",
			Detail: "10 identical calls", Postmortem: "*What happened* a loop", PostmortemAt: &at},
	}}
	w := get(setup(t, st, nil), "/v1/incidents?limit=5", key)

	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v", w.Code, w.Header())
	}
	if st.gotLimit != 5 {
		t.Fatalf("limit = %d", st.gotLimit)
	}
	var body struct {
		Incidents []map[string]any `json:"incidents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Incidents) != 1 {
		t.Fatalf("body: %s (%v)", w.Body.String(), err)
	}
	inc := body.Incidents[0]
	if inc["id"].(float64) != 7 || inc["reason"] != "loop_detected" || inc["run_key"] != "myproject/r1" ||
		inc["postmortem"] != "*What happened* a loop" || inc["postmortem_at"] == nil {
		t.Fatalf("unexpected incident: %v", inc)
	}
}

func TestEmptyResultsAreArraysNotNull(t *testing.T) {
	h := setup(t, &fakeStore{}, nil)
	if body := get(h, "/v1/incidents", key).Body.String(); !strings.Contains(body, `"incidents":[]`) {
		t.Fatalf("incidents body: %s", body)
	}
	if body := get(h, "/v1/usage", key).Body.String(); !strings.Contains(body, `"days":[]`) {
		t.Fatalf("usage body: %s", body)
	}
}

func TestUsageJSONAndWindow(t *testing.T) {
	st := &fakeStore{usage: []store.UsageDay{
		{Day: "2026-12-04", Project: "myproject", Calls: 10, BlockedCalls: 2, ErrorCalls: 1,
			InputTokens: 1000, OutputTokens: 500, CostMicros: 1_500_000, EstimatedCalls: 3},
	}}
	w := get(setup(t, st, nil), "/v1/usage?days=3", key)

	// Last 3 days = today (Dec 4) plus the 2 before it.
	if !st.gotSince.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("since = %s", st.gotSince)
	}
	var body struct {
		Since string           `json:"since"`
		Days  []map[string]any `json:"days"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Since != "2026-12-02" || len(body.Days) != 1 {
		t.Fatalf("body: %s (%v)", w.Body.String(), err)
	}
	d := body.Days[0]
	if d["date"] != "2026-12-04" || d["calls"].(float64) != 10 || d["blocked_calls"].(float64) != 2 ||
		d["cost_micros"].(float64) != 1_500_000 || d["cost_usd"].(float64) != 1.5 || d["estimated_calls"].(float64) != 3 {
		t.Fatalf("unexpected day: %v", d)
	}
}

func TestDefaultWindowIsSevenDays(t *testing.T) {
	st := &fakeStore{}
	get(setup(t, st, nil), "/v1/usage", key)
	if !st.gotSince.Equal(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("since = %s", st.gotSince)
	}
}

func TestBadParametersAreRejected(t *testing.T) {
	h := setup(t, &fakeStore{}, nil)
	for _, path := range []string{
		"/v1/incidents?limit=0", "/v1/incidents?limit=201", "/v1/incidents?limit=abc", "/v1/incidents?limit=-1",
		"/v1/usage?days=0", "/v1/usage?days=91", "/v1/usage?days=x",
	} {
		if w := get(h, path, key); w.Code != 400 {
			t.Errorf("%s: status %d, want 400", path, w.Code)
		}
	}
}

func TestDatabaseErrorIsHidden(t *testing.T) {
	st := &fakeStore{err: errors.New("dial tcp 10.0.0.5:5432: password authentication failed for user bellwether")}
	w := get(setup(t, st, nil), "/v1/incidents", key)
	if w.Code != 503 {
		t.Fatalf("status = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "10.0.0.5") || strings.Contains(w.Body.String(), "password") {
		t.Fatalf("database details leaked: %s", w.Body.String())
	}
}

func TestOnlyGETIsAllowed(t *testing.T) {
	h := setup(t, &fakeStore{}, nil)
	r := httptest.NewRequest(http.MethodPost, "/v1/incidents", nil)
	r.Header.Set(KeyHeader, key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 405 {
		t.Fatalf("POST status = %d, want 405", w.Code)
	}
}

func TestAuthDisabledChoosesProject(t *testing.T) {
	st := &fakeStore{}
	h := setup(t, st, func(o *Options) { o.AuthDisabled = true; o.Auth = nil })
	if w := get(h, "/v1/incidents?project=dev", ""); w.Code != 200 || st.gotProject != "dev" {
		t.Fatalf("status=%d project=%q", w.Code, st.gotProject)
	}
	get(h, "/v1/incidents", "")
	if st.gotProject != "" {
		t.Fatalf("no project means all, got %q", st.gotProject)
	}
}

func TestCORS(t *testing.T) {
	h := setup(t, &fakeStore{}, func(o *Options) { o.AllowedOrigin = "https://dash.example.com" })

	w := get(h, "/v1/incidents", key, "Origin", "https://dash.example.com")
	if w.Header().Get("Access-Control-Allow-Origin") != "https://dash.example.com" {
		t.Fatalf("allowed origin not echoed: %v", w.Header())
	}
	w = get(h, "/v1/incidents", key, "Origin", "https://evil.example.com")
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("other origins must not be allowed")
	}

	r := httptest.NewRequest(http.MethodOptions, "/v1/incidents", nil)
	r.Header.Set("Origin", "https://dash.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 204 || !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), KeyHeader) {
		t.Fatalf("preflight: status=%d headers=%v", rec.Code, rec.Header())
	}

	// With no origin configured, nothing is added.
	plain := setup(t, &fakeStore{}, nil)
	if get(plain, "/v1/incidents", key, "Origin", "https://dash.example.com").Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS must be off by default")
	}
}

type fakeGuard struct{ gotProject string }

func (f *fakeGuard) Status(project string) []guard.ProjectStatus {
	f.gotProject = project
	return []guard.ProjectStatus{{Project: "myproject", SpentMicros: 1_500_000, BudgetMicros: 5_000_000, InFlight: 2, BlockedRuns: 1}}
}

func TestStatusIsScopedToTheKeysProject(t *testing.T) {
	fg := &fakeGuard{}
	h := setup(t, &fakeStore{}, func(o *Options) { o.Guard = fg })
	w := get(h, "/v1/status?project=someone-else", key)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if fg.gotProject != "myproject" {
		t.Fatalf("asked the guard for %q, want the key's own project", fg.gotProject)
	}
	var body struct {
		Projects []statusJSON `json:"projects"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	p := body.Projects[0]
	if p.SpentUSD != 1.5 || p.BudgetUSD != 5 || p.InFlight != 2 || p.BlockedRuns != 1 {
		t.Fatalf("got %+v", p)
	}
}

func TestStatusNeedsAKeyAndWorksWithoutAGuard(t *testing.T) {
	h := setup(t, &fakeStore{}, nil)
	if w := get(h, "/v1/status", ""); w.Code != 401 {
		t.Fatalf("no key: %d", w.Code)
	}
	w := get(h, "/v1/status", key)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"projects":[]`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestStatusStillWorksWhenTheDatabaseIsDown(t *testing.T) {
	h := setup(t, &fakeStore{err: errors.New("db down")}, func(o *Options) { o.Guard = &fakeGuard{} })
	if w := get(h, "/v1/status", key); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
}

func TestStaticServedWithoutAKeyAndAPIStillWins(t *testing.T) {
	static := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("page")) })
	h := setup(t, &fakeStore{}, func(o *Options) { o.Static = static })
	if w := get(h, "/", ""); w.Code != 200 || w.Body.String() != "page" {
		t.Fatalf("/: %d %q", w.Code, w.Body.String())
	}
	if w := get(h, "/v1/incidents", ""); w.Code != 401 {
		t.Fatalf("the API must still demand a key: %d", w.Code)
	}
}

func TestAllProjectsKeySeesEveryProject(t *testing.T) {
	st, fg := &fakeStore{}, &fakeGuard{}
	h := setup(t, st, func(o *Options) {
		o.Guard = fg
		o.Auth = auth.NewReadStore(map[string]string{auth.Hash(key): auth.AllProjects})
	})
	for _, path := range []string{"/v1/incidents", "/v1/usage", "/v1/status"} {
		st.gotProject, fg.gotProject = "x", "x"
		if w := get(h, path+"?project=ignored", key); w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		got := st.gotProject
		if path == "/v1/status" {
			got = fg.gotProject
		}
		if got != "" {
			t.Fatalf("%s: the all-projects key must query every project, and ?project= must not change that; got %q", path, got)
		}
	}
}

func TestHistoryNeedsADatabaseButStatusDoesNot(t *testing.T) {
	h := setup(t, nil, func(o *Options) { o.Store = nil; o.Guard = &fakeGuard{} })
	for _, path := range []string{"/v1/incidents", "/v1/usage"} {
		w := get(h, path, key)
		if w.Code != 503 || !strings.Contains(w.Body.String(), "BELLWETHER_DATABASE_URL") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if w := get(h, "/v1/status", key); w.Code != 200 {
		t.Errorf("status: %d", w.Code)
	}
}

func TestAPIWrongKeysAreLimitedButTheRightKeyIsNever(t *testing.T) {
	h := setup(t, &fakeStore{}, func(o *Options) { o.Limiter = auth.NewFailureLimiter(2, time.Minute) })
	for i := 1; i <= 2; i++ {
		if w := get(h, "/v1/incidents", "bw_read_wrong"); w.Code != 401 {
			t.Fatalf("failure %d: %d", i, w.Code)
		}
	}
	w := get(h, "/v1/incidents", "bw_read_wrong")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("3rd wrong key: %d retry-after %q", w.Code, w.Header().Get("Retry-After"))
	}
	if w := get(h, "/v1/incidents", key); w.Code != 200 {
		t.Fatalf("the right key must still work: %d", w.Code)
	}
}

// Mounting the demo buttons beside the dashboard's "GET /" once panicked at
// startup with a route conflict. Building the handler is the test.
func TestDemoControlsCanBeMountedBesideTheDashboard(t *testing.T) {
	demo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	static := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := New(Options{AuthDisabled: true, Demo: demo, Static: static})
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/", 200}, {http.MethodGet, "/demo/actions", 418}, {http.MethodPost, "/demo/action/ok", 418},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}

func TestStatusReportsModeDegradedAndUnpricedModels(t *testing.T) {
	g := guard.New(guard.Options{Observe: true})
	g.NoteUnpriced("p", "mystery-model")
	h := New(Options{AuthDisabled: true, Guard: g, Degraded: func() []string { return []string{"database_down"} }})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	var got struct {
		Mode     string   `json:"mode"`
		Degraded bool     `json:"degraded"`
		Reasons  []string `json:"degraded_reasons"`
		Unpriced []string `json:"unpriced_models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Mode != "observe" || !got.Degraded || len(got.Reasons) != 1 || got.Reasons[0] != "database_down" ||
		len(got.Unpriced) != 1 || got.Unpriced[0] != "mystery-model" {
		t.Fatalf("%s", rec.Body)
	}
}

func TestStatusIsNotDegradedByDefault(t *testing.T) {
	h := New(Options{AuthDisabled: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if !strings.Contains(rec.Body.String(), `"degraded":false`) || !strings.Contains(rec.Body.String(), `"degraded_reasons":[]`) {
		t.Fatalf("%s", rec.Body)
	}
}
