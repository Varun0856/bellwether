// Package config loads Bellwether settings from environment variables.
//
// Everything has a safe default except API keys: the gateway refuses to start
// without keys unless authentication is explicitly disabled.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Varun0856/bellwether/internal/guard"
)

// modelName is deliberately strict: the name goes straight into an API request.
var headerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Config is the full gateway configuration.
type Config struct {
	Listen       string
	AdminListen  string
	Upstreams    map[string]*url.URL // provider name -> fixed upstream
	Keys         map[string]string   // sha256 hash -> project name
	AuthDisabled bool
	MaxBodyBytes int64
	// UpstreamTimeout bounds the wait for upstream response headers.
	UpstreamTimeout time.Duration
	EventBuffer     int
	PricesFile      string
	EventsLog       bool // write one JSON line per call to stdout

	// Guard rails.
	Limits        *guard.Limits
	LoopThreshold int           // identical calls in a row that trip the breaker; 0 = off
	LoopCooldown  time.Duration // how long a tripped run stays blocked

	// SlackWebhookURL is a secret: anyone holding it can post to the channel.
	// Empty disables Slack alerts.
	SlackWebhookURL string
	// TeamsWebhookURL is a Microsoft Teams "Workflows" webhook. Also a secret.
	TeamsWebhookURL string
	// WebhookURL receives every incident as signed JSON, for tools such as
	// Zapier, n8n or an on-call system. WebhookSecret signs the requests.
	WebhookURL    string
	WebhookSecret string

	// DatabaseURL is a secret (it contains the password). Empty disables
	// persistence: the gateway still works, but history and budgets are lost
	// on restart.
	DatabaseURL string
	// RequireDatabase makes the gateway refuse to start when the database is
	// unreachable, instead of starting without persistence.
	RequireDatabase bool

	// AnthropicAPIKey is a secret: the operator's own key, used only to write
	// postmortems. Empty disables them (incidents are still saved).
	AnthropicAPIKey string
	// PostmortemModel is the model that writes postmortems.
	PostmortemModel string

	// KeysFile and ReadKeysFile are optional files of name:hash lines that are
	// re-read when they change, so keys can be added or revoked without a
	// restart. They add to BELLWETHER_KEYS and BELLWETHER_READ_KEYS.
	KeysFile     string
	ReadKeysFile string
	// ClientIPHeader is the header a reverse proxy fills with the caller's
	// address, used to rate-limit wrong keys per caller. Empty uses the
	// connection address.
	ClientIPHeader string
	// AuthFailLimit is how many wrong keys one address may send per minute
	// before it is answered 429. Zero turns the limit off (default 30).
	AuthFailLimit int
	// EventsRetention is how long call records are kept (default 90 days, the
	// longest range the API serves). Zero keeps them forever.
	EventsRetention time.Duration
	// IncidentsRetention is how long incidents and postmortems are kept
	// (default 365 days). Zero keeps them forever.
	IncidentsRetention time.Duration
	// APIListen is where the read-only API listens, such as 127.0.0.1:9091.
	// Empty turns the API off.
	APIListen string
	// APIAllowedOrigin is the one browser origin allowed to call the API.
	APIAllowedOrigin string

	// MaxConcurrent is how many calls one project may have in flight at once.
	// Zero means no cap.
	MaxConcurrent int

	// Observe detects and alerts but never blocks a call (BELLWETHER_MODE=observe).
	Observe bool
	// BudgetWarnPercents are budget levels that send a heads-up alert
	// (default 80). BELLWETHER_BUDGET_WARN_PERCENTS=off turns them off.
	BudgetWarnPercents []int
	// BudgetFailClosed refuses calls for budgeted projects until today's spend
	// has been loaded from the database (BELLWETHER_BUDGET_FAIL_MODE=closed).
	BudgetFailClosed bool
}

// Load reads configuration using getenv (os.Getenv in production).
func Load(getenv func(string) string) (*Config, error) {
	c := &Config{
		Listen:          str(getenv, "BELLWETHER_LISTEN", ":8080"),
		AdminListen:     str(getenv, "BELLWETHER_ADMIN_LISTEN", "127.0.0.1:9090"),
		Upstreams:       map[string]*url.URL{},
		MaxBodyBytes:    64 << 20,
		UpstreamTimeout: 10 * time.Minute,
		EventBuffer:     10000,
		PricesFile:      getenv("BELLWETHER_PRICES_FILE"),
		EventsLog:       str(getenv, "BELLWETHER_EVENTS_LOG", "stdout") != "off",
		LoopThreshold:   10,
		LoopCooldown:    5 * time.Minute,
		PostmortemModel: "claude-sonnet-5-5",
	}

	var err error
	if c.AuthDisabled, err = boolean(getenv, "BELLWETHER_AUTH_DISABLED"); err != nil {
		return nil, err
	}
	insecure, err := boolean(getenv, "BELLWETHER_ALLOW_INSECURE_UPSTREAM")
	if err != nil {
		return nil, err
	}

	if v := getenv("BELLWETHER_MAX_BODY_MB"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 || n > 1024 {
			return nil, errors.New("BELLWETHER_MAX_BODY_MB must be a whole number from 1 to 1024")
		}
		c.MaxBodyBytes = n << 20
	}
	if v := getenv("BELLWETHER_UPSTREAM_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			return nil, errors.New("BELLWETHER_UPSTREAM_TIMEOUT must be a duration of at least 1s, such as 5m")
		}
		c.UpstreamTimeout = d
	}
	if v := getenv("BELLWETHER_EVENT_BUFFER"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 10_000_000 {
			return nil, errors.New("BELLWETHER_EVENT_BUFFER must be a whole number from 1 to 10000000")
		}
		c.EventBuffer = n
	}

	c.Limits, err = guard.ParseLimits(
		getenv("BELLWETHER_DAILY_BUDGET_USD"),
		getenv("BELLWETHER_PROJECT_BUDGETS_USD"),
	)
	if err != nil {
		return nil, fmt.Errorf("budget settings: %w", err)
	}
	if v := getenv("BELLWETHER_LOOP_THRESHOLD"); v != "" {
		n, err := strconv.Atoi(v)
		// 1 would trip on every call, so only 0 (off) or 2 and up are valid.
		if err != nil || n == 1 || n < 0 || n > 1000 {
			return nil, errors.New("BELLWETHER_LOOP_THRESHOLD must be 0 (off) or a whole number from 2 to 1000")
		}
		c.LoopThreshold = n
	}
	if v := getenv("BELLWETHER_LOOP_COOLDOWN"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			return nil, errors.New("BELLWETHER_LOOP_COOLDOWN must be a duration of at least 1s, such as 5m")
		}
		c.LoopCooldown = d
	}

	if v := strings.TrimSpace(getenv("BELLWETHER_SLACK_WEBHOOK_URL")); v != "" {
		u, err := url.Parse(v)
		// The message deliberately does not repeat the value: it is a secret.
		if err != nil || u.Scheme != "https" || u.Host == "" || strings.ContainsAny(v, " \t\r\n") {
			return nil, errors.New("BELLWETHER_SLACK_WEBHOOK_URL must be a valid https URL")
		}
		c.SlackWebhookURL = v
	}

	if v := strings.TrimSpace(getenv("BELLWETHER_TEAMS_WEBHOOK_URL")); v != "" {
		if err := webhookURL("BELLWETHER_TEAMS_WEBHOOK_URL", v, false); err != nil {
			return nil, err
		}
		c.TeamsWebhookURL = v
	}
	if v := strings.TrimSpace(getenv("BELLWETHER_WEBHOOK_URL")); v != "" {
		if err := webhookURL("BELLWETHER_WEBHOOK_URL", v, true); err != nil {
			return nil, err
		}
		c.WebhookURL = v
	}
	if v := strings.TrimSpace(getenv("BELLWETHER_WEBHOOK_SECRET")); v != "" {
		if c.WebhookURL == "" {
			return nil, errors.New("BELLWETHER_WEBHOOK_SECRET is set but BELLWETHER_WEBHOOK_URL is empty")
		}
		if len(v) < 16 || strings.ContainsAny(v, " \t\r\n") {
			return nil, errors.New("BELLWETHER_WEBHOOK_SECRET must be at least 16 characters with no spaces")
		}
		c.WebhookSecret = v
	}

	if v := strings.TrimSpace(getenv("BELLWETHER_DATABASE_URL")); v != "" {
		// Not echoed in the error: it contains the password.
		if !strings.HasPrefix(v, "postgres://") && !strings.HasPrefix(v, "postgresql://") {
			return nil, errors.New("BELLWETHER_DATABASE_URL must start with postgres:// or postgresql://")
		}
		c.DatabaseURL = v
	}
	if c.RequireDatabase, err = boolean(getenv, "BELLWETHER_REQUIRE_DATABASE"); err != nil {
		return nil, err
	}
	if c.RequireDatabase && c.DatabaseURL == "" {
		return nil, errors.New("BELLWETHER_REQUIRE_DATABASE is set but BELLWETHER_DATABASE_URL is empty")
	}

	if v := strings.TrimSpace(getenv("BELLWETHER_ANTHROPIC_API_KEY")); v != "" {
		// Not echoed in the error: it is a secret.
		if strings.ContainsAny(v, " \t\r\n") {
			return nil, errors.New("BELLWETHER_ANTHROPIC_API_KEY must not contain spaces or line breaks")
		}
		c.AnthropicAPIKey = v
	}
	if v := strings.TrimSpace(getenv("BELLWETHER_POSTMORTEM_MODEL")); v != "" {
		if !modelName.MatchString(v) {
			return nil, errors.New("BELLWETHER_POSTMORTEM_MODEL must be a model name such as claude-sonnet-5-5")
		}
		c.PostmortemModel = v
	}

	c.KeysFile = strings.TrimSpace(getenv("BELLWETHER_KEYS_FILE"))
	c.ReadKeysFile = strings.TrimSpace(getenv("BELLWETHER_READ_KEYS_FILE"))
	if v := strings.TrimSpace(getenv("BELLWETHER_CLIENT_IP_HEADER")); v != "" {
		if !headerName.MatchString(v) {
			return nil, errors.New("BELLWETHER_CLIENT_IP_HEADER must be a header name such as X-Forwarded-For")
		}
		c.ClientIPHeader = v
	}
	c.AuthFailLimit = 30
	if v := strings.TrimSpace(getenv("BELLWETHER_AUTH_FAIL_LIMIT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 1_000_000 {
			return nil, errors.New("BELLWETHER_AUTH_FAIL_LIMIT must be a whole number from 0 (off) to 1000000")
		}
		c.AuthFailLimit = n
	}
	if c.EventsRetention, err = retentionDays(getenv, "BELLWETHER_EVENTS_RETENTION_DAYS", 90); err != nil {
		return nil, err
	}
	if c.IncidentsRetention, err = retentionDays(getenv, "BELLWETHER_INCIDENTS_RETENTION_DAYS", 365); err != nil {
		return nil, err
	}

	c.APIListen = strings.TrimSpace(getenv("BELLWETHER_API_LISTEN"))
	if c.APIListen != "" {
		if _, _, err := net.SplitHostPort(c.APIListen); err != nil {
			return nil, errors.New("BELLWETHER_API_LISTEN must look like host:port, for example 127.0.0.1:9091")
		}
		// With auth off the API would show every project's data to anyone who
		// can reach it, so it may only listen on this machine.
		if c.AuthDisabled && !isLoopback(c.APIListen) {
			return nil, errors.New("BELLWETHER_API_LISTEN must be a loopback address (127.0.0.1) while BELLWETHER_AUTH_DISABLED is set")
		}
	}
	if v := strings.TrimSpace(getenv("BELLWETHER_API_ALLOWED_ORIGIN")); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
			u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return nil, errors.New("BELLWETHER_API_ALLOWED_ORIGIN must be an origin such as https://dashboard.example.com, with no path")
		}
		c.APIAllowedOrigin = v
	}

	if v := getenv("BELLWETHER_MAX_CONCURRENT"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 || n > 100000 {
			return nil, errors.New("BELLWETHER_MAX_CONCURRENT must be 0 (no cap) or a whole number up to 100000")
		}
		c.MaxConcurrent = n
	}

	switch m := strings.ToLower(strings.TrimSpace(getenv("BELLWETHER_MODE"))); m {
	case "", "enforce":
	case "observe":
		c.Observe = true
	default:
		return nil, errors.New("BELLWETHER_MODE must be enforce or observe")
	}
	if c.BudgetWarnPercents, err = warnPercents(getenv("BELLWETHER_BUDGET_WARN_PERCENTS")); err != nil {
		return nil, err
	}
	switch m := strings.ToLower(strings.TrimSpace(getenv("BELLWETHER_BUDGET_FAIL_MODE"))); m {
	case "", "open":
	case "closed":
		c.BudgetFailClosed = true
	default:
		return nil, errors.New("BELLWETHER_BUDGET_FAIL_MODE must be open or closed")
	}

	defaults := map[string]string{
		"openai":    "https://api.openai.com",
		"anthropic": "https://api.anthropic.com",
	}
	for name, def := range defaults {
		raw := str(getenv, "BELLWETHER_UPSTREAM_"+strings.ToUpper(name), def)
		u, err := parseUpstream(raw, insecure)
		if err != nil {
			return nil, fmt.Errorf("BELLWETHER_UPSTREAM_%s: %w", strings.ToUpper(name), err)
		}
		c.Upstreams[name] = u
	}

	return c, nil
}

// SetKeys validates the key list against the auth mode.
func (c *Config) SetKeys(keys map[string]string) error {
	if len(keys) == 0 && !c.AuthDisabled {
		return errors.New("no API keys configured: run `bellwether keygen` and set BELLWETHER_KEYS, " +
			"or set BELLWETHER_AUTH_DISABLED=true for local development only")
	}
	c.Keys = keys
	return nil
}

func parseUpstream(raw string, insecure bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%q is not a valid URL", raw)
	}
	if u.Scheme != "https" && !(insecure && u.Scheme == "http") {
		return nil, errors.New("must use https (set BELLWETHER_ALLOW_INSECURE_UPSTREAM=true only for tests)")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("must not contain credentials, a query or a fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

func str(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

func boolean(getenv func(string) string, key string) (bool, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", key)
	}
	return b, nil
}

// isLoopback reports whether a host:port address only listens on this machine.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// retentionDays reads a whole number of days (0 = keep forever) as a duration.
// The ceiling stops a typo like 36500000 from overflowing time.Duration.
func retentionDays(getenv func(string) string, key string, def int) (time.Duration, error) {
	days := def
	if v := strings.TrimSpace(getenv(key)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 3650 {
			return 0, fmt.Errorf("%s must be a whole number of days from 0 (keep forever) to 3650", key)
		}
		days = n
	}
	return time.Duration(days) * 24 * time.Hour, nil
}

// webhookURL checks an alert destination. It must be https, because it carries
// incident details and, for Teams, works like a password. A plain-http address
// is allowed only when loopbackHTTP is set and it points at this machine, so
// a local receiver can be tried out. The error never repeats the value.
func webhookURL(name, v string, loopbackHTTP bool) error {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || strings.ContainsAny(v, " \t\r\n") {
		return errors.New(name + " must be a valid https URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	if loopbackHTTP && u.Scheme == "http" {
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return nil
		}
	}
	return errors.New(name + " must be a valid https URL")
}

// warnPercents parses a list such as "50,80,90". Empty means the default (80),
// and "off" means none. Each level must be a whole number from 1 to 99.
func warnPercents(raw string) ([]int, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "":
		return []int{80}, nil
	case "off", "none":
		return nil, nil
	}
	seen := map[int]bool{}
	var out []int
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > 99 {
			return nil, errors.New("BELLWETHER_BUDGET_WARN_PERCENTS must be whole numbers from 1 to 99 such as 50,80,90, or off")
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out, nil
}
