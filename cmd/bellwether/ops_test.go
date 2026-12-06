package main

import (
	"os"
	"testing"

	"github.com/Varun0856/bellwether/internal/demo"
)

func TestLocalAddr(t *testing.T) {
	for in, want := range map[string]string{
		"0.0.0.0:9090":   "127.0.0.1:9090",
		":8080":          "127.0.0.1:8080",
		"[::]:9090":      "127.0.0.1:9090",
		"127.0.0.1:9091": "127.0.0.1:9091",
		"10.1.2.3:9090":  "10.1.2.3:9090",
		"localhost:8080": "localhost:8080",
		"not-an-address": "not-an-address",
	} {
		if got := localAddr(in); got != want {
			t.Errorf("localAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSetDefaultKeepsOperatorValues(t *testing.T) {
	t.Setenv("BELLWETHER_TEST_A", "mine")
	setDefault("BELLWETHER_TEST_A", "default")
	if got := envOr("BELLWETHER_TEST_A", "x"); got != "mine" {
		t.Fatalf("operator value overwritten: %q", got)
	}
	t.Setenv("BELLWETHER_TEST_B", "")
	setDefault("BELLWETHER_TEST_B", "default")
	if got := envOr("BELLWETHER_TEST_B", "x"); got != "default" {
		t.Fatalf("default not applied: %q", got)
	}
}

func TestDemoIgnoresTheOperatorsRealSettings(t *testing.T) {
	// A normal .env: real keys, a real upstream, real budgets, auth on or off.
	for k, v := range map[string]string{
		"BELLWETHER_KEYS":                "prod:abc",
		"BELLWETHER_READ_KEYS":           "prod:def",
		"BELLWETHER_UPSTREAM_OPENAI":     "https://api.openai.com",
		"BELLWETHER_UPSTREAM_ANTHROPIC":  "https://api.anthropic.com",
		"BELLWETHER_AUTH_DISABLED":       "true",
		"BELLWETHER_DAILY_BUDGET_USD":    "500",
		"BELLWETHER_PROJECT_BUDGETS_USD": "prod:100",
		"BELLWETHER_LOOP_THRESHOLD":      "0",
		"BELLWETHER_MAX_CONCURRENT":      "1",
		"BELLWETHER_LISTEN":              "127.0.0.1:18080",
		"BELLWETHER_SLACK_WEBHOOK_URL":   "https://hooks.slack.com/services/T/B/X",
		"BELLWETHER_KEYS_FILE":           "/etc/bellwether/keys",
		"BELLWETHER_READ_KEYS_FILE":      "/etc/bellwether/read-keys",
	} {
		t.Setenv(k, v)
	}
	applyDemoEnv("http://127.0.0.1:5555")

	want := map[string]string{
		"BELLWETHER_KEYS":                demo.KeysEnv(),
		"BELLWETHER_READ_KEYS":           demo.ReadKeysEnv(),
		"BELLWETHER_UPSTREAM_OPENAI":     "http://127.0.0.1:5555",
		"BELLWETHER_UPSTREAM_ANTHROPIC":  "http://127.0.0.1:5555",
		"BELLWETHER_AUTH_DISABLED":       "false",
		"BELLWETHER_DAILY_BUDGET_USD":    "",
		"BELLWETHER_PROJECT_BUDGETS_USD": demo.ProjectBudget + ":" + demo.BudgetUSD,
		"BELLWETHER_LOOP_THRESHOLD":      "5",
		"BELLWETHER_MAX_CONCURRENT":      "",
		"BELLWETHER_KEYS_FILE":           "",
		"BELLWETHER_READ_KEYS_FILE":      "",
	}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s = %q, want %q: the demo must not use the operator's value", k, got, v)
		}
	}
	// Where to listen and where to report stay under the operator's control.
	if os.Getenv("BELLWETHER_LISTEN") != "127.0.0.1:18080" {
		t.Error("the operator's listen address must be kept")
	}
	if os.Getenv("BELLWETHER_SLACK_WEBHOOK_URL") == "" {
		t.Error("the operator's Slack webhook must be kept so alerts can be seen")
	}
}
