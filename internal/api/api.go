// Package api is a small read-only HTTP API over what Bellwether has recorded:
// incidents with their postmortems, and daily usage. A dashboard or script
// uses it. It never changes anything, and it only ever returns metadata.
//
// It runs on its own listener, separate from the gateway and the admin port,
// so it can be exposed without exposing /metrics or the proxy.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/store"
)

// KeyHeader carries a read-only API key (bw_read_...). Gateway keys are refused.
const KeyHeader = "X-Bellwether-Key"

const (
	defaultLimit = 50
	maxLimit     = 200
	defaultDays  = 7
	maxDays      = 90
)

// Store is what the API reads. *store.Store satisfies it.
type Store interface {
	ListIncidents(ctx context.Context, project string, limit int) ([]store.Incident, error)
	DailyUsage(ctx context.Context, project string, since time.Time) ([]store.UsageDay, error)
}

// Guard is what the status endpoint reads. *guard.Guard satisfies it.
type Guard interface {
	Status(project string) []guard.ProjectStatus
}

// Options configures the API.
type Options struct {
	// Store may be nil (no database): incidents and usage then answer 503.
	Store Store
	// Guard feeds /v1/status. Without it that endpoint returns an empty list.
	Guard Guard
	// Static, when set, serves the dashboard at everything the API does not
	// handle. It needs no key: it holds no data.
	Static http.Handler
	// Degraded, when set, lists why Bellwether's own guard rails are weaker
	// than configured right now (empty when everything is normal).
	Degraded func() []string
	// Demo, when set, is mounted at /demo/ and does its own authentication.
	// Only `bellwether demo` sets it.
	Demo http.Handler
	Auth *auth.Store // built with auth.NewReadStore
	// AuthDisabled is for local development: no key is needed, and the caller
	// may pick a project with ?project= (or see all of them).
	AuthDisabled bool
	// Limiter answers 429 to addresses that keep sending wrong keys. Nil means
	// no limit. ClientIPHeader is the header your reverse proxy fills with the
	// caller's address (see auth.ClientIP).
	Limiter        *auth.FailureLimiter
	ClientIPHeader string
	// AllowedOrigin is the one browser origin allowed to call the API
	// (CORS), such as https://dashboard.example.com. Empty means none.
	AllowedOrigin string
	Logger        *slog.Logger
}

// Handler serves the API.
type Handler struct {
	opts Options
	log  *slog.Logger
	mux  *http.ServeMux
	now  func() time.Time
}

// New builds the handler.
func New(opts Options) *Handler {
	h := &Handler{opts: opts, log: opts.Logger, mux: http.NewServeMux(), now: time.Now}
	if h.log == nil {
		h.log = slog.Default()
	}
	h.mux.HandleFunc("GET /v1/incidents", h.incidents)
	h.mux.HandleFunc("GET /v1/usage", h.usage)
	h.mux.HandleFunc("GET /v1/status", h.status)
	if opts.Demo != nil {
		h.mux.Handle("GET /demo/", opts.Demo)
		h.mux.Handle("POST /demo/", opts.Demo)
	}
	if opts.Static != nil {
		h.mux.Handle("GET /", opts.Static)
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if origin := h.opts.AllowedOrigin; origin != "" && r.Header.Get("Origin") == origin {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET")
			w.Header().Set("Access-Control-Allow-Headers", KeyHeader)
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	h.mux.ServeHTTP(w, r)
}

// project works out which project the caller may see. An empty string with
// ok=true means every project, which only happens with auth disabled.
func (h *Handler) project(w http.ResponseWriter, r *http.Request) (project string, ok bool) {
	if h.opts.AuthDisabled {
		return r.URL.Query().Get("project"), true
	}
	name, found := h.opts.Auth.Authenticate(r.Header.Get(KeyHeader))
	if !found {
		if wait, limited := h.opts.Limiter.Fail(auth.ClientIP(r, h.opts.ClientIPHeader)); limited {
			secs := int((wait + time.Second - 1) / time.Second)
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeError(w, http.StatusTooManyRequests, "too many invalid keys from this address; wait before trying again")
			return "", false
		}
		writeError(w, http.StatusUnauthorized, "missing or invalid "+KeyHeader)
		return "", false
	}
	// The reserved all-projects read key sees everything.
	if name == auth.AllProjects {
		return "", true
	}
	// A key only ever sees its own project, whatever ?project= says.
	return name, true
}

type incidentJSON struct {
	ID           int64      `json:"id"`
	Time         time.Time  `json:"time"`
	Project      string     `json:"project"`
	RunKey       string     `json:"run_key"`
	Reason       string     `json:"reason"`
	Detail       string     `json:"detail"`
	Postmortem   string     `json:"postmortem"`
	PostmortemAt *time.Time `json:"postmortem_at"`
}

func (h *Handler) incidents(w http.ResponseWriter, r *http.Request) {
	project, ok := h.project(w, r)
	if !ok || !h.haveStore(w) {
		return
	}
	limit, ok := intParam(w, r, "limit", defaultLimit, 1, maxLimit)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	rows, err := h.opts.Store.ListIncidents(ctx, project, limit)
	if err != nil {
		h.storeError(w, err)
		return
	}
	out := make([]incidentJSON, 0, len(rows))
	for _, inc := range rows {
		out = append(out, incidentJSON{
			ID: inc.ID, Time: inc.Time.UTC(), Project: inc.Project, RunKey: inc.RunKey,
			Reason: inc.Reason, Detail: inc.Detail, Postmortem: inc.Postmortem, PostmortemAt: inc.PostmortemAt,
		})
	}
	writeJSON(w, map[string]any{"incidents": out})
}

type usageJSON struct {
	Date           string  `json:"date"`
	Project        string  `json:"project"`
	Calls          int64   `json:"calls"`
	BlockedCalls   int64   `json:"blocked_calls"`
	ErrorCalls     int64   `json:"error_calls"`
	InputTokens    int64   `json:"input_tokens"`
	OutputTokens   int64   `json:"output_tokens"`
	CostMicros     int64   `json:"cost_micros"`
	CostUSD        float64 `json:"cost_usd"`
	EstimatedCalls int64   `json:"estimated_calls"`
}

func (h *Handler) usage(w http.ResponseWriter, r *http.Request) {
	project, ok := h.project(w, r)
	if !ok || !h.haveStore(w) {
		return
	}
	days, ok := intParam(w, r, "days", defaultDays, 1, maxDays)
	if !ok {
		return
	}
	// "Last N days" means today plus the N-1 days before it, by UTC date.
	y, m, d := h.now().UTC().Date()
	since := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(days - 1))

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rows, err := h.opts.Store.DailyUsage(ctx, project, since)
	if err != nil {
		h.storeError(w, err)
		return
	}
	out := make([]usageJSON, 0, len(rows))
	for _, u := range rows {
		out = append(out, usageJSON{
			Date: u.Day, Project: u.Project, Calls: u.Calls, BlockedCalls: u.BlockedCalls,
			ErrorCalls: u.ErrorCalls, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CostMicros: u.CostMicros, CostUSD: float64(u.CostMicros) / 1e6, EstimatedCalls: u.EstimatedCalls,
		})
	}
	writeJSON(w, map[string]any{"since": since.Format("2006-01-02"), "days": out})
}

type statusJSON struct {
	Project         string  `json:"project"`
	SpentMicros     int64   `json:"spent_micros"`
	SpentUSD        float64 `json:"spent_usd"`
	BudgetMicros    int64   `json:"budget_micros"`
	BudgetUSD       float64 `json:"budget_usd"`
	BudgetExhausted bool    `json:"budget_exhausted"`
	InFlight        int     `json:"in_flight"`
	BlockedRuns     int     `json:"blocked_runs"`
}

// status reports the live guard state: today's spend against budget, calls in
// flight, and runs paused by the loop breaker. It reads memory only, so it
// works even when the database is down. The numbers are this instance's.
func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	project, ok := h.project(w, r)
	if !ok {
		return
	}
	out := []statusJSON{}
	if h.opts.Guard != nil {
		for _, p := range h.opts.Guard.Status(project) {
			out = append(out, statusJSON{
				Project: p.Project, SpentMicros: p.SpentMicros, SpentUSD: float64(p.SpentMicros) / 1e6,
				BudgetMicros: p.BudgetMicros, BudgetUSD: float64(p.BudgetMicros) / 1e6,
				BudgetExhausted: p.BudgetExhausted, InFlight: p.InFlight, BlockedRuns: p.BlockedRuns,
			})
		}
	}
	resp := map[string]any{"time": h.now().UTC(), "projects": out}
	if m, ok := h.opts.Guard.(interface {
		Mode() string
		UnpricedModels() []string
	}); ok {
		resp["mode"] = m.Mode()
		resp["unpriced_models"] = m.UnpricedModels()
	}
	reasons := []string{}
	if h.opts.Degraded != nil {
		reasons = h.opts.Degraded()
	}
	resp["degraded"] = len(reasons) > 0
	resp["degraded_reasons"] = reasons
	writeJSON(w, resp)
}

// haveStore answers 503 when the gateway runs without a database, so history
// endpoints fail cleanly while live status keeps working.
func (h *Handler) haveStore(w http.ResponseWriter) bool {
	if h.opts.Store != nil {
		return true
	}
	writeError(w, http.StatusServiceUnavailable, "history needs a database: set BELLWETHER_DATABASE_URL")
	return false
}

// storeError logs the real cause but tells the caller nothing about the database.
func (h *Handler) storeError(w http.ResponseWriter, err error) {
	if !errors.Is(err, context.Canceled) {
		h.log.Warn("api query failed", "error", err.Error())
	}
	writeError(w, http.StatusServiceUnavailable, "the database is unavailable")
}

func intParam(w http.ResponseWriter, r *http.Request, name string, def, min, max int) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		writeError(w, http.StatusBadRequest, name+" must be a whole number from "+strconv.Itoa(min)+" to "+strconv.Itoa(max))
		return 0, false
	}
	return n, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
