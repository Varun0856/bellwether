package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaults(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Upstreams["openai"].Host != "api.openai.com" || c.Upstreams["anthropic"].Host != "api.anthropic.com" {
		t.Fatalf("unexpected upstreams: %v", c.Upstreams)
	}
	if c.AdminListen != "127.0.0.1:9090" {
		t.Fatalf("admin must default to loopback, got %s", c.AdminListen)
	}
}

func TestInsecureUpstreamRejected(t *testing.T) {
	if _, err := Load(env(map[string]string{"BELLWETHER_UPSTREAM_OPENAI": "http://evil.example"})); err == nil {
		t.Fatal("http upstream must be rejected by default")
	}
	if _, err := Load(env(map[string]string{
		"BELLWETHER_UPSTREAM_OPENAI":         "http://127.0.0.1:1",
		"BELLWETHER_ALLOW_INSECURE_UPSTREAM": "true",
	})); err != nil {
		t.Fatalf("http upstream allowed when explicitly enabled: %v", err)
	}
}

func TestBadValues(t *testing.T) {
	for k, v := range map[string]string{
		"BELLWETHER_MAX_BODY_MB":        "0",
		"BELLWETHER_UPSTREAM_TIMEOUT":   "soon",
		"BELLWETHER_EVENT_BUFFER":       "-1",
		"BELLWETHER_AUTH_DISABLED":      "maybe",
		"BELLWETHER_UPSTREAM_ANTHROPIC": "https://user:pw@api.anthropic.com",
		"BELLWETHER_UPSTREAM_OPENAI":    "https://api.openai.com?x=1",
	} {
		if _, err := Load(env(map[string]string{k: v})); err == nil {
			t.Errorf("%s=%q should be rejected", k, v)
		}
	}
}

func TestKeysRequiredUnlessAuthDisabled(t *testing.T) {
	c, _ := Load(env(nil))
	if err := c.SetKeys(nil); err == nil {
		t.Fatal("must refuse to start with no keys")
	}
	c, _ = Load(env(map[string]string{"BELLWETHER_AUTH_DISABLED": "true"}))
	if err := c.SetKeys(nil); err != nil {
		t.Fatalf("auth disabled should allow no keys: %v", err)
	}
}

func TestGuardDefaults(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.LoopThreshold != 10 || c.LoopCooldown != 5*time.Minute {
		t.Fatalf("threshold=%d cooldown=%s", c.LoopThreshold, c.LoopCooldown)
	}
	if c.Limits == nil || c.Limits.DailyBudget("anyone") != 0 {
		t.Fatal("budget must default to unlimited")
	}
}

func TestGuardSettings(t *testing.T) {
	c, err := Load(env(map[string]string{
		"BELLWETHER_DAILY_BUDGET_USD":    "25",
		"BELLWETHER_PROJECT_BUDGETS_USD": "varun0856:50",
		"BELLWETHER_LOOP_THRESHOLD":      "0",
		"BELLWETHER_LOOP_COOLDOWN":       "30s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Limits.DailyBudget("varun0856") != 50_000_000 || c.Limits.DailyBudget("x") != 25_000_000 {
		t.Fatal("budgets not applied")
	}
	if c.LoopThreshold != 0 || c.LoopCooldown != 30*time.Second {
		t.Fatalf("threshold=%d cooldown=%s", c.LoopThreshold, c.LoopCooldown)
	}
}

func TestBadGuardSettings(t *testing.T) {
	for k, v := range map[string]string{
		"BELLWETHER_DAILY_BUDGET_USD":    "lots",
		"BELLWETHER_PROJECT_BUDGETS_USD": "nocolon",
		"BELLWETHER_LOOP_THRESHOLD":      "1",
		"BELLWETHER_LOOP_COOLDOWN":       "soon",
	} {
		if _, err := Load(env(map[string]string{k: v})); err == nil {
			t.Errorf("%s=%q should be rejected", k, v)
		}
	}
}

func TestSlackWebhook(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.SlackWebhookURL != "" {
		t.Fatalf("slack must default to off: %v %q", err, c.SlackWebhookURL)
	}
	c, err = Load(env(map[string]string{"BELLWETHER_SLACK_WEBHOOK_URL": "https://hooks.slack.com/services/T0/B0/xyz"}))
	if err != nil || c.SlackWebhookURL == "" {
		t.Fatalf("valid webhook rejected: %v", err)
	}
}

func TestBadSlackWebhookIsRejectedWithoutEchoingIt(t *testing.T) {
	for _, bad := range []string{"http://hooks.slack.com/services/SECRET", "not a url SECRET", "https://"} {
		_, err := Load(env(map[string]string{"BELLWETHER_SLACK_WEBHOOK_URL": bad}))
		if err == nil {
			t.Errorf("%q should be rejected", bad)
			continue
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("error message must not repeat the webhook value: %v", err)
		}
	}
}

func TestPostmortemSettings(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.AnthropicAPIKey != "" || c.PostmortemModel != "claude-sonnet-5-5" {
		t.Fatalf("defaults wrong: %+v %v", c, err)
	}
	c, err = Load(env(map[string]string{
		"BELLWETHER_ANTHROPIC_API_KEY": "sk-ant-test",
		"BELLWETHER_POSTMORTEM_MODEL":  "claude-opus-5-5",
	}))
	if err != nil || c.AnthropicAPIKey != "sk-ant-test" || c.PostmortemModel != "claude-opus-5-5" {
		t.Fatalf("valid settings rejected: %v", err)
	}
}

func TestBadPostmortemSettings(t *testing.T) {
	_, err := Load(env(map[string]string{"BELLWETHER_ANTHROPIC_API_KEY": "sk-ant-SECRET with space"}))
	if err == nil {
		t.Fatal("a key containing spaces must be rejected")
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error must not repeat the key: %v", err)
	}
	for _, bad := range []string{"has space", "bad/model", "-leading", strings.Repeat("a", 65)} {
		if _, err := Load(env(map[string]string{"BELLWETHER_POSTMORTEM_MODEL": bad})); err == nil {
			t.Errorf("model %q should be rejected", bad)
		}
	}
}

func TestAPISettings(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.APIListen != "" || c.APIAllowedOrigin != "" {
		t.Fatalf("API must default to off: %v", err)
	}
	c, err = Load(env(map[string]string{
		"BELLWETHER_API_LISTEN":         "127.0.0.1:9091",
		"BELLWETHER_API_ALLOWED_ORIGIN": "https://dash.example.com",
	}))
	if err != nil || c.APIListen != "127.0.0.1:9091" || c.APIAllowedOrigin != "https://dash.example.com" {
		t.Fatalf("valid API settings rejected: %v", err)
	}
}

func TestBadAPISettings(t *testing.T) {
	for _, listen := range []string{"9091", "not an address"} {
		if _, err := Load(env(map[string]string{"BELLWETHER_API_LISTEN": listen})); err == nil {
			t.Errorf("listen %q should be rejected", listen)
		}
	}
	for _, origin := range []string{"dash.example.com", "https://dash.example.com/", "ftp://x.com", "https://u:p@x.com", "*"} {
		if _, err := Load(env(map[string]string{"BELLWETHER_API_ALLOWED_ORIGIN": origin})); err == nil {
			t.Errorf("origin %q should be rejected", origin)
		}
	}
}

func TestAPIWithAuthDisabledMustBeLoopback(t *testing.T) {
	disabled := map[string]string{"BELLWETHER_AUTH_DISABLED": "true"}
	for _, ok := range []string{"127.0.0.1:9091", "localhost:9091", "[::1]:9091"} {
		disabled["BELLWETHER_API_LISTEN"] = ok
		if _, err := Load(env(disabled)); err != nil {
			t.Errorf("%q should be allowed: %v", ok, err)
		}
	}
	for _, bad := range []string{":9091", "0.0.0.0:9091", "10.0.0.5:9091"} {
		disabled["BELLWETHER_API_LISTEN"] = bad
		if _, err := Load(env(disabled)); err == nil {
			t.Errorf("%q must be rejected while auth is disabled", bad)
		}
	}
}

func TestMaxConcurrent(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.MaxConcurrent != 0 {
		t.Fatalf("must default to no cap: %v %d", err, c.MaxConcurrent)
	}
	c, err = Load(env(map[string]string{"BELLWETHER_MAX_CONCURRENT": "32"}))
	if err != nil || c.MaxConcurrent != 32 {
		t.Fatalf("valid cap rejected: %v", err)
	}
	for _, bad := range []string{"-1", "abc", "1.5", "100001"} {
		if _, err := Load(env(map[string]string{"BELLWETHER_MAX_CONCURRENT": bad})); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestRetentionDefaultsAndValidation(t *testing.T) {
	cfg, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EventsRetention != 90*24*time.Hour || cfg.IncidentsRetention != 365*24*time.Hour {
		t.Fatalf("defaults: %v %v", cfg.EventsRetention, cfg.IncidentsRetention)
	}
	cfg, err = Load(env(map[string]string{"BELLWETHER_EVENTS_RETENTION_DAYS": "0", "BELLWETHER_INCIDENTS_RETENTION_DAYS": "30"}))
	if err != nil || cfg.EventsRetention != 0 || cfg.IncidentsRetention != 30*24*time.Hour {
		t.Fatalf("explicit: %v %+v", err, cfg)
	}
	for _, bad := range []string{"-1", "abc", "3651", "1.5", "36500000000"} {
		if _, err := Load(env(map[string]string{"BELLWETHER_EVENTS_RETENTION_DAYS": bad})); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestAuthSettings(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.AuthFailLimit != 30 || c.ClientIPHeader != "" || c.KeysFile != "" {
		t.Fatalf("defaults: %v %+v", err, c)
	}
	c, err = Load(env(map[string]string{
		"BELLWETHER_AUTH_FAIL_LIMIT": "0", "BELLWETHER_CLIENT_IP_HEADER": "X-Forwarded-For",
		"BELLWETHER_KEYS_FILE": "/etc/bw/keys", "BELLWETHER_READ_KEYS_FILE": "/etc/bw/read",
	}))
	if err != nil || c.AuthFailLimit != 0 || c.ClientIPHeader != "X-Forwarded-For" ||
		c.KeysFile != "/etc/bw/keys" || c.ReadKeysFile != "/etc/bw/read" {
		t.Fatalf("explicit: %v %+v", err, c)
	}
	for k, v := range map[string]string{
		"BELLWETHER_AUTH_FAIL_LIMIT":  "-1",
		"BELLWETHER_CLIENT_IP_HEADER": "X Forwarded\r\nEvil: 1",
	} {
		if _, err := Load(env(map[string]string{k: v})); err == nil {
			t.Errorf("%s=%q must be rejected", k, v)
		}
	}
}
