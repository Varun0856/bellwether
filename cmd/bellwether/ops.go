package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Varun0856/bellwether/internal/demo"
)

// localAddr turns a listen address into one a client on this machine can dial:
// an empty or wildcard host becomes 127.0.0.1.
func localAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// healthcheck exits 0 when this gateway answers on its admin port. The
// container image has no shell or curl, so Docker's HEALTHCHECK runs this.
func healthcheck() {
	addr := localAddr(envOr("BELLWETHER_ADMIN_LISTEN", "127.0.0.1:9090"))
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		os.Exit(1)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		os.Exit(1)
	}
}

// setDefault sets an environment variable only when the operator has not.
func setDefault(key, value string) {
	if os.Getenv(key) == "" {
		os.Setenv(key, value)
	}
}

// demoMain runs a complete, self-contained demo: a fake provider, the real
// gateway pointed at it, and three scripted agents. Settings the operator
// already made (a database, Slack, ports) are respected, so the demo can feed
// a real database and a real Slack channel.
func demoMain() {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	provider := &http.Server{Handler: demo.Provider{}, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = provider.Serve(ln) }()
	providerURL := "http://" + ln.Addr().String()

	setDefault("BELLWETHER_KEYS", demo.KeysEnv())
	setDefault("BELLWETHER_READ_KEYS", demo.ReadKeysEnv())
	setDefault("BELLWETHER_UPSTREAM_OPENAI", providerURL)
	setDefault("BELLWETHER_UPSTREAM_ANTHROPIC", providerURL)
	setDefault("BELLWETHER_ALLOW_INSECURE_UPSTREAM", "true")
	setDefault("BELLWETHER_LISTEN", "127.0.0.1:8080")
	setDefault("BELLWETHER_ADMIN_LISTEN", "127.0.0.1:9090")
	setDefault("BELLWETHER_API_LISTEN", "127.0.0.1:9091")
	setDefault("BELLWETHER_PROJECT_BUDGETS_USD", demo.ProjectBudget+":"+demo.BudgetUSD)
	setDefault("BELLWETHER_LOOP_THRESHOLD", "5")
	setDefault("BELLWETHER_LOOP_COOLDOWN", "1m")
	setDefault("BELLWETHER_EVENTS_LOG", "off")

	gateway := "http://" + localAddr(os.Getenv("BELLWETHER_LISTEN"))
	admin := "http://" + localAddr(os.Getenv("BELLWETHER_ADMIN_LISTEN"))
	api := "http://" + localAddr(os.Getenv("BELLWETHER_API_LISTEN"))

	fmt.Printf(`
Bellwether demo. A fake provider and three scripted agents, no real keys or money.

  gateway   %s
  metrics   %s/metrics
  api       %s   (needs BELLWETHER_DATABASE_URL)

  demo-support-agent    healthy traffic
  demo-research-agent   gets stuck in a loop after about 15 seconds
  demo-budget-test      spends its tiny budget after about 30 seconds

Read-only API key: %s

These demo keys are public. Never expose a demo gateway to a network.
Set BELLWETHER_SLACK_WEBHOOK_URL to see the alerts arrive in Slack.
Press Ctrl-C to stop.

`, gateway, admin, api, demo.ReadKey(demo.ProjectSupport))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		if waitReady(ctx, admin+"/readyz", 30*time.Second) {
			demo.Run(ctx, demo.Config{GatewayURL: gateway, Out: os.Stdout})
		}
	}()

	if err := run(); err != nil {
		slog.Error("bellwether stopped", "error", err)
		cancel()
		os.Exit(1)
	}
}

// waitReady polls url until it answers 200, the timeout passes or ctx ends.
func waitReady(ctx context.Context, url string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: time.Second}
	for time.Now().Before(deadline) {
		if resp, err := client.Get(url); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
	return false
}
