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

func TestDatabaseSettings(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.DatabaseURL != "" || c.RequireDatabase {
		t.Fatalf("database must default to off: %v", err)
	}
	c, err = Load(env(map[string]string{
		"BELLWETHER_DATABASE_URL":     "postgres://u:p@localhost:5432/db?sslmode=disable",
		"BELLWETHER_REQUIRE_DATABASE": "true",
	}))
	if err != nil || c.DatabaseURL == "" || !c.RequireDatabase {
		t.Fatalf("valid database settings rejected: %v", err)
	}
}

func TestBadDatabaseSettings(t *testing.T) {
	_, err := Load(env(map[string]string{"BELLWETHER_DATABASE_URL": "mysql://u:SECRETPW@h/db"}))
	if err == nil {
		t.Fatal("non-postgres URL must be rejected")
	}
	if strings.Contains(err.Error(), "SECRETPW") {
		t.Fatalf("error must not repeat the URL: %v", err)
	}
	if _, err := Load(env(map[string]string{"BELLWETHER_REQUIRE_DATABASE": "true"})); err == nil {
		t.Fatal("requiring a database without a URL must be rejected")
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

func TestAlertDestinations(t *testing.T) {
	c, err := Load(env(map[string]string{
		"BELLWETHER_AUTH_DISABLED":     "true",
		"BELLWETHER_TEAMS_WEBHOOK_URL": "https://prod.example.logic.azure.com/workflows/abc",
		"BELLWETHER_WEBHOOK_URL":       "http://127.0.0.1:5678/webhook/bw",
		"BELLWETHER_WEBHOOK_SECRET":    "a-long-shared-secret",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.TeamsWebhookURL == "" || c.WebhookURL == "" || c.WebhookSecret == "" {
		t.Fatalf("not loaded: %+v", c)
	}
}

func TestBadAlertDestinations(t *testing.T) {
	base := map[string]string{"BELLWETHER_AUTH_DISABLED": "true"}
	for name, extra := range map[string]map[string]string{
		"teams over http":          {"BELLWETHER_TEAMS_WEBHOOK_URL": "http://127.0.0.1/x"},
		"webhook over public http": {"BELLWETHER_WEBHOOK_URL": "http://hooks.example.com/x"},
		"webhook not a url":        {"BELLWETHER_WEBHOOK_URL": "not a url"},
		"secret without url":       {"BELLWETHER_WEBHOOK_SECRET": "a-long-shared-secret"},
		"short secret":             {"BELLWETHER_WEBHOOK_URL": "https://h.example.com/x", "BELLWETHER_WEBHOOK_SECRET": "short"},
	} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		_, err := Load(env(m))
		if err == nil {
			t.Errorf("%s: want an error", name)
			continue
		}
		for _, v := range extra {
			if strings.Contains(err.Error(), v) {
				t.Errorf("%s: the error repeats a secret value: %v", name, err)
			}
		}
	}
}

func TestModeAndBudgetSettings(t *testing.T) {
	base := map[string]string{"BELLWETHER_AUTH_DISABLED": "true"}
	with := func(kv ...string) func(string) string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return env(m)
	}
	c, err := Load(with())
	if err != nil || c.Observe || c.BudgetFailClosed || len(c.BudgetWarnPercents) != 1 || c.BudgetWarnPercents[0] != 80 {
		t.Fatalf("defaults wrong: %v %+v", err, c)
	}
	c, err = Load(with("BELLWETHER_MODE", "observe", "BELLWETHER_BUDGET_FAIL_MODE", "closed", "BELLWETHER_BUDGET_WARN_PERCENTS", "90, 50,80,50"))
	if err != nil || !c.Observe || !c.BudgetFailClosed || len(c.BudgetWarnPercents) != 3 || c.BudgetWarnPercents[0] != 50 || c.BudgetWarnPercents[2] != 90 {
		t.Fatalf("not parsed: %v %+v", err, c)
	}
	if c, err = Load(with("BELLWETHER_BUDGET_WARN_PERCENTS", "off")); err != nil || len(c.BudgetWarnPercents) != 0 {
		t.Fatalf("off must mean none: %v %+v", err, c)
	}
	for _, bad := range [][]string{
		{"BELLWETHER_MODE", "dry"}, {"BELLWETHER_BUDGET_FAIL_MODE", "maybe"},
		{"BELLWETHER_BUDGET_WARN_PERCENTS", "100"}, {"BELLWETHER_BUDGET_WARN_PERCENTS", "0"}, {"BELLWETHER_BUDGET_WARN_PERCENTS", "a,b"},
	} {
		if _, err := Load(with(bad...)); err == nil {
			t.Errorf("%v: want an error", bad)
		}
	}
}
