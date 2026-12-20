// Package gateway is the data plane: a reverse proxy that sits between an AI
// agent and a model provider.
//
// Design rules, in priority order:
//  1. Never break a call. Observation is passive; any failure in it is
//     swallowed. Nothing here depends on a database or any other service.
//  2. Never send traffic anywhere the operator did not configure. Upstreams are
//     fixed at startup; the request path cannot choose a host.
//  3. Never keep secrets or content. Provider keys pass through untouched and
//     are not logged; prompts and completions are never stored.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/events"
	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/metrics"
	"github.com/Varun0856/bellwether/internal/pricing"
	"github.com/Varun0856/bellwether/internal/usage"
)

const (
	// KeyHeader carries the Bellwether key. It is removed before forwarding.
	KeyHeader = "X-Bellwether-Key"
	// RunHeader optionally groups calls into one agent run. Removed before forwarding.
	RunHeader = "X-Bellwether-Run-Id"
)

// Options are the gateway's dependencies.
type Options struct {
	Upstreams    map[string]*url.URL
	Auth         *auth.Store
	AuthDisabled bool
	// AuthLimiter answers 429 to addresses that keep sending wrong keys.
	// Nil means no limit. Correct keys are never limited.
	AuthLimiter *auth.FailureLimiter
	// ClientIPHeader names the header your reverse proxy fills with the
	// caller's address, used only to tell callers apart for AuthLimiter.
	ClientIPHeader string
	Prices         *pricing.Table
	Bus            *events.Bus
	Metrics        *metrics.Registry
	Logger         *slog.Logger
	MaxBodyBytes   int64
	// ResponseHeaderTimeout bounds waiting for upstream response headers.
	ResponseHeaderTimeout time.Duration
	// Transport overrides the upstream transport (tests).
	Transport http.RoundTripper
	// Guard enforces budgets and loop protection. Nil disables both.
	Guard *guard.Guard
	// OnIncident is told about every incident the guard raises. It runs on the
	// response path, so it must return quickly and never block.
	OnIncident func(guard.Incident)
}

// Gateway is an http.Handler.
type Gateway struct {
	opts     Options
	proxies  map[string]*httputil.ReverseProxy
	inflight atomic.Int64
}

type ctxKey struct{}

// call is the per-request record shared between the handler, the proxy hooks
// and the observer.
type call struct {
	id       string
	start    time.Time
	project  string
	runID    string
	key      string // what the guard tracks: the run, or the project
	provider string
	method   string
	path     string
	status   int
	ttfb     time.Duration
	stream   bool
	prov     usage.Provider
	body     *hashBody // hash of the request body as it streams to the provider
}

// New builds a gateway.
func New(o Options) *Gateway {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Metrics == nil {
		o.Metrics = metrics.New()
	}
	g := &Gateway{opts: o, proxies: map[string]*httputil.ReverseProxy{}}

	tr := o.Transport
	if tr == nil {
		tr = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          200,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: o.ResponseHeaderTimeout,
		}
	}

	g.opts.Metrics.Describe("bellwether_requests_total", "Proxied calls by provider and status class.")
	g.opts.Metrics.Describe("bellwether_tokens_total", "Tokens observed, by provider and kind.")
	g.opts.Metrics.Describe("bellwether_cost_micros_total", "Estimated spend in micro-USD.")
	g.opts.Metrics.Describe("bellwether_cost_unknown_total", "Successful calls priced by the fallback estimate, or with no usage reported.")
	g.opts.Metrics.Describe("bellwether_cost_estimated_micros_total", "Spend in micro-USD estimated with the fallback price (unlisted models).")
	g.opts.Metrics.Describe("bellwether_events_dropped_total", "Events dropped because the queue was full.")
	g.opts.Metrics.Describe("bellwether_auth_failures_total", "Requests rejected for a missing or invalid Bellwether key.")
	g.opts.Metrics.Describe("bellwether_upstream_errors_total", "Calls that could not reach the provider.")
	g.opts.Metrics.Describe("bellwether_blocked_total", "Calls blocked by the guard, by reason.")
	g.opts.Metrics.Describe("bellwether_incidents_total", "Incidents raised by the guard, by reason.")
	g.opts.Metrics.Describe("bellwether_inflight_requests", "Requests currently being proxied.")
	g.opts.Metrics.Gauge("bellwether_inflight_requests", g.inflight.Load)
	if o.Bus != nil {
		g.opts.Metrics.Describe("bellwether_events_dropped", "Events dropped because the queue was full.")
		g.opts.Metrics.Gauge("bellwether_events_dropped", o.Bus.Dropped)
	}

	for name, up := range o.Upstreams {
		up := up
		name := name
		prov := usage.Provider(name)
		g.proxies[name] = &httputil.ReverseProxy{
			Transport:     tr,
			FlushInterval: -1, // flush every write: streaming must not be delayed
			Rewrite: func(pr *httputil.ProxyRequest) {
				c := pr.In.Context().Value(ctxKey{}).(*call)
				pr.Out.URL.Scheme = up.Scheme
				pr.Out.URL.Host = up.Host
				pr.Out.URL.Path = up.Path + c.path
				pr.Out.URL.RawPath = ""
				pr.Out.Host = up.Host
				pr.Out.Header.Del(KeyHeader)
				pr.Out.Header.Del(RunHeader)
				// Read plain bodies so usage can be parsed without a decompressor.
				pr.Out.Header.Set("Accept-Encoding", "identity")
			},
			ModifyResponse: func(resp *http.Response) error {
				c, _ := resp.Request.Context().Value(ctxKey{}).(*call)
				if c == nil {
					return nil
				}
				c.status = resp.StatusCode
				c.ttfb = time.Since(c.start)
				mode := modeFor(resp.Header.Get("Content-Type"))
				c.stream = mode == modeSSE
				resp.Body = newObserver(resp.Body, mode, resp.StatusCode, prov, func(obs observation) {
					g.record(c, obs, true)
				})
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				c, _ := r.Context().Value(ctxKey{}).(*call)
				status := http.StatusBadGateway
				kind := "bellwether_upstream_unreachable"
				if errors.Is(err, context.DeadlineExceeded) {
					status, kind = http.StatusGatewayTimeout, "bellwether_upstream_timeout"
				}
				if errors.Is(err, context.Canceled) {
					// The client went away; nothing to answer.
					status, kind = 499, "client_closed_request"
				}
				g.opts.Metrics.Add("bellwether_upstream_errors_total", 1, "provider", name)
				if c != nil {
					c.status = status
					// Not counted by the guard: these are failures of the path to
					// the provider, not behaviour of the agent.
					g.record(c, observation{aborted: true, errorType: kind}, false)
				}
				if status == 499 {
					return
				}
				writeError(w, status, kind, "Bellwether could not get a response from the provider.")
			},
			ErrorLog: slog.NewLogLogger(o.Logger.Handler(), slog.LevelDebug),
		}
	}
	return g
}

// ServeHTTP implements http.Handler.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	provider, rest, ok := splitPath(r.URL.Path)
	proxy := g.proxies[provider]
	if !ok || proxy == nil {
		writeError(w, http.StatusNotFound, "bellwether_unknown_route",
			"Use /openai/... or /anthropic/... as the base URL prefix.")
		return
	}

	project := "anonymous"
	if !g.opts.AuthDisabled {
		name, ok := g.opts.Auth.Authenticate(r.Header.Get(KeyHeader))
		if !ok {
			if wait, limited := g.opts.AuthLimiter.Fail(auth.ClientIP(r, g.opts.ClientIPHeader)); limited {
				w.Header().Set("Retry-After", strconv.Itoa(retrySeconds(wait)))
				writeError(w, http.StatusTooManyRequests, "bellwether_too_many_failures",
					"Too many invalid keys from this address. Wait before trying again.")
				return
			}
			g.opts.Metrics.Add("bellwether_auth_failures_total", 1)
			writeError(w, http.StatusUnauthorized, "bellwether_invalid_key",
				"Missing or invalid "+KeyHeader+" header.")
			return
		}
		project = name
	}

	c := &call{
		id:       newID(),
		start:    time.Now(),
		project:  project,
		runID:    cleanRunID(r.Header.Get(RunHeader)),
		provider: provider,
		method:   r.Method,
		path:     rest,
		prov:     usage.Provider(provider),
	}
	c.key = guard.RunKey(project, c.runID)

	// The guard check is in-memory only, so it adds no measurable latency and
	// cannot fail because some other service is down.
	if g.opts.Guard != nil {
		if d := g.opts.Guard.Check(project, c.key); !d.Allowed {
			g.block(w, c, d)
			return
		}
		// Hold a slot until the response has been fully sent, streams included:
		// ReverseProxy.ServeHTTP only returns once the body has been copied.
		end, d := g.opts.Guard.Begin(project)
		if !d.Allowed {
			g.block(w, c, d)
			return
		}
		defer end()
	}

	g.inflight.Add(1)
	defer g.inflight.Add(-1)

	if g.opts.MaxBodyBytes > 0 && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, g.opts.MaxBodyBytes)
	}
	if r.Body != nil && r.Body != http.NoBody {
		// Hash the body while it streams through (no copy, nothing stored), so
		// the loop breaker can spot an agent asking the very same thing.
		c.body = newHashBody(r.Body)
		r.Body = c.body
	}

	w.Header().Set("X-Bellwether-Call-Id", c.id)
	proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, c)))
}

// block answers a call the guard refused. The provider is never contacted.
// It uses 429 so SDKs treat it as "slow down" rather than a hard failure.
func (g *Gateway) block(w http.ResponseWriter, c *call, d guard.Decision) {
	secs := int(math.Ceil(d.RetryAfter.Seconds()))
	if secs < 1 {
		secs = 1
	}
	kind := "bellwether_" + string(d.Reason)

	var msg string
	switch d.Reason {
	case guard.ReasonStateUnavailable:
		msg = "Bellwether is still loading today's spend from its database. Retry in a few seconds."
	case guard.ReasonBudget:
		msg = "The daily budget for this project is used up. Calls resume at 00:00 UTC."
	case guard.ReasonConcurrency:
		msg = "This project has too many calls in flight at once. Retry in a moment."
	default:
		msg = fmt.Sprintf("This run was paused because it repeated the same call many times in a row. It resumes in about %d seconds.", secs)
	}

	g.opts.Metrics.Add("bellwether_blocked_total", 1, "reason", string(d.Reason))
	if g.opts.Bus != nil {
		g.opts.Bus.Emit(events.Event{
			ID:        c.id,
			Time:      c.start.UTC(),
			Project:   c.project,
			Provider:  c.provider,
			Method:    c.method,
			Path:      c.path,
			Status:    http.StatusTooManyRequests,
			ErrorType: kind,
			RunID:     c.runID,
		})
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	w.Header().Set("X-Bellwether-Call-Id", c.id)
	writeError(w, http.StatusTooManyRequests, kind, msg)
}

// record turns a finished call into guard state, an event and metrics. It runs
// once per call. viaUpstream is true when the provider actually answered.
func (g *Gateway) record(c *call, obs observation, viaUpstream bool) {
	defer func() { _ = recover() }()

	// Exact cost for priced models. Any other model gets a deliberately high
	// estimate, so an unlisted model can never slip past a budget.
	cost, costKnown, haveUsage := g.opts.Prices.Estimate(obs.usage)

	// Update the guard before emitting the event, so anything that waits for
	// the event can rely on the guard already knowing about this call.
	if viaUpstream && g.opts.Guard != nil {
		fp := guard.Fingerprint{Model: obs.usage.Model, Input: obs.usage.Input, Output: obs.usage.Output, Request: c.body.sum()}
		for _, inc := range g.opts.Guard.Record(c.project, c.key, cost, fp) {
			g.raise(inc)
		}
	}

	// A model with no price is estimated high; say so once, loudly, so the
	// operator adds its price instead of wondering why budgets trip early.
	if viaUpstream && haveUsage && !costKnown && g.opts.Guard != nil {
		if inc, first := g.opts.Guard.NoteUnpriced(c.project, obs.usage.Model); first {
			g.raise(inc)
		}
	}

	ev := events.Event{
		ID:          c.id,
		Time:        c.start.UTC(),
		Project:     c.project,
		Provider:    c.provider,
		Method:      c.method,
		Path:        c.path,
		Model:       obs.usage.Model,
		Status:      c.status,
		DurationMS:  time.Since(c.start).Milliseconds(),
		TTFBMS:      c.ttfb.Milliseconds(),
		Stream:      c.stream,
		Input:       obs.usage.Input,
		Output:      obs.usage.Output,
		CacheRead:   obs.usage.CacheRead,
		CacheWrite:  obs.usage.CacheWrite,
		UsageKnown:  obs.usage.Known,
		CostMicros:  cost, // an estimate when CostKnown is false
		CostKnown:   costKnown,
		RunID:       c.runID,
		ErrorType:   obs.errorType,
		Aborted:     obs.aborted,
		Truncated:   obs.truncated,
		BytesServed: obs.bytes,
	}
	m := g.opts.Metrics
	m.Add("bellwether_requests_total", 1, "provider", c.provider, "status_class", statusClass(c.status))
	if obs.usage.Known {
		m.Add("bellwether_tokens_total", obs.usage.Input, "provider", c.provider, "kind", "input")
		m.Add("bellwether_tokens_total", obs.usage.Output, "provider", c.provider, "kind", "output")
		m.Add("bellwether_tokens_total", obs.usage.CacheRead, "provider", c.provider, "kind", "cache_read")
		m.Add("bellwether_tokens_total", obs.usage.CacheWrite, "provider", c.provider, "kind", "cache_write")
	}
	switch {
	case costKnown:
		m.Add("bellwether_cost_micros_total", cost, "provider", c.provider)
	case haveUsage:
		m.Add("bellwether_cost_estimated_micros_total", cost, "provider", c.provider)
		m.Add("bellwether_cost_unknown_total", 1, "provider", c.provider)
	case c.status >= 200 && c.status < 300:
		m.Add("bellwether_cost_unknown_total", 1, "provider", c.provider)
	}

	// Last, on purpose: once the event is visible to a consumer, every metric
	// for this call has already been counted.
	if g.opts.Bus != nil {
		g.opts.Bus.Emit(ev)
	}
}

// raise counts, logs and forwards an incident.
func (g *Gateway) raise(inc guard.Incident) {
	g.opts.Metrics.Add("bellwether_incidents_total", 1, "reason", string(inc.Reason))
	g.opts.Logger.Warn("incident",
		"reason", string(inc.Reason), "project", inc.Project, "run", inc.Key, "detail", inc.Detail)
	if g.opts.OnIncident != nil {
		g.opts.OnIncident(inc)
	}
}

// splitPath turns "/openai/v1/chat/completions" into ("openai", "/v1/chat/completions").
// The remainder is cleaned so ".." cannot escape the upstream's base path.
func splitPath(p string) (provider, rest string, ok bool) {
	p = strings.TrimPrefix(p, "/")
	provider, rest, _ = strings.Cut(p, "/")
	if provider == "" {
		return "", "", false
	}
	rest = path.Clean("/" + rest)
	return provider, rest, true
}

func cleanRunID(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 128 {
		s = s[:128]
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.', r == ':':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func statusClass(s int) string {
	switch {
	case s >= 200 && s < 300:
		return "2xx"
	case s >= 300 && s < 400:
		return "3xx"
	case s >= 400 && s < 500:
		return "4xx"
	case s >= 500:
		return "5xx"
	}
	return "other"
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

func writeError(w http.ResponseWriter, status int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":{"type":"` + kind + `","message":"` + msg + `"}}`))
}

// retrySeconds rounds a wait up to whole seconds, at least 1, for Retry-After.
func retrySeconds(d time.Duration) int {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		return 1
	}
	return secs
}

// hashBody hashes a request body as the proxy reads it. It never buffers or
// keeps the content. The sum is only trusted once the whole body was read.
type hashBody struct {
	mu  sync.Mutex
	rc  io.ReadCloser
	h   hash.Hash
	eof bool
}

func newHashBody(rc io.ReadCloser) *hashBody { return &hashBody{rc: rc, h: sha256.New()} }

func (b *hashBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	b.mu.Lock()
	b.h.Write(p[:n])
	if err == io.EOF {
		b.eof = true
	}
	b.mu.Unlock()
	return n, err
}

func (b *hashBody) Close() error { return b.rc.Close() }

// sum returns a non-zero hash of the whole body, or zero when it is unknown
// (no body, or the provider answered before the body was fully sent).
func (b *hashBody) sum() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.eof {
		return 0
	}
	v := binary.BigEndian.Uint64(b.h.Sum(nil)[:8])
	if v == 0 {
		v = 1
	}
	return v
}
