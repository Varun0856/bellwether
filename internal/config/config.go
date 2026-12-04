// Package config loads Bellwether settings from environment variables.
//
// Everything has a safe default except API keys: the gateway refuses to start
// without keys unless authentication is explicitly disabled.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Varun0856/bellwether/internal/guard"
)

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

	// DatabaseURL is a secret (it contains the password). Empty disables
	// persistence: the gateway still works, but history and budgets are lost
	// on restart.
	DatabaseURL string
	// RequireDatabase makes the gateway refuse to start when the database is
	// unreachable, instead of starting without persistence.
	RequireDatabase bool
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
