package config

import "testing"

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
