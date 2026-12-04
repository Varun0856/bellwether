// Command bellwether runs the Bellwether gateway.
//
//	bellwether              run the gateway
//	bellwether keygen       create an API key and print its hash
//	bellwether test-alert   send a sample alert to the configured Slack webhook
//	bellwether version      print the version
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/config"
	"github.com/Varun0856/bellwether/internal/events"
	"github.com/Varun0856/bellwether/internal/gateway"
	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/metrics"
	"github.com/Varun0856/bellwether/internal/notify"
	"github.com/Varun0856/bellwether/internal/pricing"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "keygen":
			keygen()
			return
		case "test-alert":
			testAlert()
			return
		case "version", "--version":
			fmt.Println("bellwether", version)
			return
		case "serve":
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q (try: keygen, test-alert, version)\n", os.Args[1])
			os.Exit(2)
		}
	}
	if err := run(); err != nil {
		slog.Error("bellwether stopped", "error", err)
		os.Exit(1)
	}
}

func keygen() {
	key, hash, err := auth.Generate()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Printf("API key (shown once, give it to your agent as the %s header):\n  %s\n\n", gateway.KeyHeader, key)
	fmt.Printf("Add this to BELLWETHER_KEYS on the server (name:hash, comma separated):\n  myproject:%s\n", hash)
}

// testAlert sends one sample alert so you can check the webhook works before
// you need it for real.
func testAlert() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if cfg.SlackWebhookURL == "" {
		fmt.Fprintln(os.Stderr, "error: BELLWETHER_SLACK_WEBHOOK_URL is not set")
		os.Exit(1)
	}

	s := notify.NewSlack(cfg.SlackWebhookURL, 1, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	s.Start()
	s.Notify(guard.Incident{
		Reason:  guard.ReasonBudget,
		Project: "test",
		Key:     "test",
		Detail:  "this is a test alert from bellwether test-alert",
		Time:    time.Now(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s.Close(ctx)

	if s.Sent() != 1 {
		fmt.Fprintln(os.Stderr, "error: the alert was not delivered (see the warning above)")
		os.Exit(1)
	}
	fmt.Println("test alert sent: check your Slack channel")
}

// warnUnknownBudgets catches typos: a budget for a project name that has no
// API key would silently never apply.
func warnUnknownBudgets(logger *slog.Logger, cfg *config.Config) {
	if cfg.AuthDisabled {
		return
	}
	known := map[string]bool{}
	for _, name := range cfg.Keys {
		known[name] = true
	}
	for _, name := range cfg.Limits.Projects() {
		if !known[name] {
			logger.Warn("project budget names a project with no API key, so it will never apply", "project", name)
		}
	}
}

func run() error {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	keys, err := auth.ParseKeys(os.Getenv("BELLWETHER_KEYS"))
	if err != nil {
		return fmt.Errorf("BELLWETHER_KEYS: %w", err)
	}
	if err := cfg.SetKeys(keys); err != nil {
		return err
	}
	if cfg.AuthDisabled {
		logger.Warn("authentication is disabled; use this for local development only")
	}
	warnUnknownBudgets(logger, cfg)

	prices := pricing.Default()
	if cfg.PricesFile != "" {
		if err := prices.LoadOverrides(cfg.PricesFile); err != nil {
			return err
		}
	}

	var sinks []events.Sink
	if cfg.EventsLog {
		sinks = append(sinks, events.NewJSONLSink(os.Stdout))
	}
	bus := events.NewBus(cfg.EventBuffer, sinks...)
	bus.Start()

	grd := guard.New(guard.Options{
		Limits:        cfg.Limits,
		LoopThreshold: cfg.LoopThreshold,
		Cooldown:      cfg.LoopCooldown,
	})
	logger.Info("guard rails active", "loop_threshold", cfg.LoopThreshold, "loop_cooldown", cfg.LoopCooldown.String())

	reg := metrics.New()

	var slack *notify.Slack
	var onIncident func(guard.Incident)
	if cfg.SlackWebhookURL != "" {
		slack = notify.NewSlack(cfg.SlackWebhookURL, 100, logger)
		slack.Start()
		onIncident = func(inc guard.Incident) { slack.Notify(inc) }
		reg.Describe("bellwether_slack_alerts_sent", "Slack alerts delivered.")
		reg.Describe("bellwether_slack_alerts_failed", "Slack alerts that could not be delivered.")
		reg.Describe("bellwether_slack_alerts_dropped", "Slack alerts dropped because the queue was full.")
		reg.Gauge("bellwether_slack_alerts_sent", slack.Sent)
		reg.Gauge("bellwether_slack_alerts_failed", slack.Failed)
		reg.Gauge("bellwether_slack_alerts_dropped", slack.Dropped)
		logger.Info("slack alerts enabled")
	} else {
		logger.Info("slack alerts disabled (BELLWETHER_SLACK_WEBHOOK_URL not set)")
	}

	gw := gateway.New(gateway.Options{
		Upstreams:             cfg.Upstreams,
		Auth:                  auth.NewStore(cfg.Keys),
		AuthDisabled:          cfg.AuthDisabled,
		Prices:                prices,
		Bus:                   bus,
		Metrics:               reg,
		Logger:                logger,
		MaxBodyBytes:          cfg.MaxBodyBytes,
		ResponseHeaderTimeout: cfg.UpstreamTimeout,
		Guard:                 grd,
		OnIncident:            onIncident,
	})

	// No WriteTimeout: streamed responses can legitimately run for minutes.
	main := &http.Server{
		Addr:              cfg.Listen,
		Handler:           gw,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	shuttingDown := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-shuttingDown:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	mux.Handle("/metrics", reg.Handler())
	admin := &http.Server{
		Addr:              cfg.AdminListen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
	}

	errc := make(chan error, 2)
	go func() {
		logger.Info("gateway listening", "addr", cfg.Listen, "version", version)
		errc <- main.ListenAndServe()
	}()
	go func() {
		logger.Info("admin listening", "addr", cfg.AdminListen)
		errc <- admin.ListenAndServe()
	}()

	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-stop.Done():
	}

	logger.Info("shutting down: finishing in-flight calls")
	close(shuttingDown)
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	_ = main.Shutdown(ctx) // no new calls, so no new incidents after this
	if slack != nil {
		slack.Close(ctx) // deliver queued alerts before exiting
	}
	bus.Close(ctx)
	_ = admin.Shutdown(ctx)
	return nil
}
