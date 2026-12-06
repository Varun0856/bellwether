// Command bellwether runs the Bellwether gateway.
//
//	bellwether              run the gateway
//	bellwether keygen       create an API key and print its hash
//	bellwether test-alert   send a sample alert to the configured Slack webhook
//	bellwether version      print the version
//	bellwether demo         run a self-contained demo with a fake provider
//	bellwether healthcheck  exit 0 if a running gateway is healthy (for Docker)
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

	"github.com/Varun0856/bellwether/internal/api"
	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/config"
	"github.com/Varun0856/bellwether/internal/dashboard"
	"github.com/Varun0856/bellwether/internal/events"
	"github.com/Varun0856/bellwether/internal/explain"
	"github.com/Varun0856/bellwether/internal/gateway"
	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/metrics"
	"github.com/Varun0856/bellwether/internal/notify"
	"github.com/Varun0856/bellwether/internal/postmortem"
	"github.com/Varun0856/bellwether/internal/pricing"
	"github.com/Varun0856/bellwether/internal/store"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "keygen":
			keygen(os.Args[2:])
			return
		case "test-alert":
			testAlert()
			return
		case "demo":
			demoMain()
			return
		case "healthcheck":
			healthcheck()
			return
		case "version", "--version":
			fmt.Println("bellwether", version)
			return
		case "serve":
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q (try: keygen, demo, test-alert, healthcheck, version)\n", os.Args[1])
			os.Exit(2)
		}
	}
	if err := run(); err != nil {
		slog.Error("bellwether stopped", "error", err)
		os.Exit(1)
	}
}

func keygen(args []string) {
	if len(args) > 2 || (len(args) > 0 && args[0] != "read") {
		fmt.Fprintln(os.Stderr, "usage: bellwether keygen [read [project|--all]]")
		os.Exit(2)
	}
	if len(args) >= 1 { // a read-only key for the dashboard and API
		project := "myproject"
		if len(args) == 2 {
			project = args[1]
			if project == "--all" {
				project = auth.AllProjects
			}
		}
		key, hash, err := auth.GenerateRead()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Printf("Read-only API key (shown once, send it as the %s header to the API):\n  %s\n\n", api.KeyHeader, key)
		fmt.Printf("Add this to BELLWETHER_READ_KEYS on the server (project:hash, comma separated).\n")
		if project == auth.AllProjects {
			fmt.Printf("This key can see every project. Keep it to yourself:\n  %s:%s\n", project, hash)
		} else {
			fmt.Printf("It can see only that project, so use the same name as the gateway key:\n  %s:%s\n", project, hash)
		}
		return
	}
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

// connectStore opens the database and applies migrations.
//
// A database problem must never stop agent traffic, so by default a failure
// here is logged and the gateway starts without persistence (nil store, nil
// error). Only when the operator sets BELLWETHER_REQUIRE_DATABASE does it
// return an error, and then the gateway refuses to start.
func connectStore(cfg *config.Config, logger *slog.Logger) (*store.Store, error) {
	if cfg.DatabaseURL == "" {
		logger.Info("persistence disabled (BELLWETHER_DATABASE_URL not set): history and budgets are lost on restart")
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err == nil {
		if err = st.Migrate(ctx); err != nil {
			_ = st.Close()
			st = nil
		}
	}
	if err != nil {
		if cfg.RequireDatabase {
			return nil, fmt.Errorf("database: %w", err)
		}
		logger.Error("database unavailable: running WITHOUT persistence, budgets start from zero",
			"error", err.Error())
		return nil, nil
	}
	logger.Info("database connected, migrations applied")
	return st, nil
}

// restoreSpend reloads today's spend so a restart does not reset budgets.
func restoreSpend(st *store.Store, grd *guard.Guard, logger *slog.Logger) {
	if st == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	spent, err := st.SpendSince(ctx, grd.TodayStart())
	if err != nil {
		logger.Error("could not restore today's spend: budgets start from zero", "error", err.Error())
		return
	}
	grd.Restore(spent)
	logger.Info("restored today's spend", "projects", len(spent))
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
	readKeys, err := auth.ParseKeys(os.Getenv("BELLWETHER_READ_KEYS"))
	if err != nil {
		return fmt.Errorf("BELLWETHER_READ_KEYS: %w", err)
	}
	if cfg.APIListen != "" && !cfg.AuthDisabled && len(readKeys) == 0 {
		return errors.New("BELLWETHER_API_LISTEN is set but BELLWETHER_READ_KEYS is empty: run `bellwether keygen read`")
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

	reg := metrics.New()

	// Persistence: events go to Postgres through a background writer.
	st, err := connectStore(cfg, logger)
	if err != nil {
		return err
	}
	var sinks []events.Sink
	if cfg.EventsLog {
		sinks = append(sinks, events.NewJSONLSink(os.Stdout))
	}
	var writer *store.Writer
	if st != nil {
		writer = store.NewWriter(st, store.WriterOptions{}, logger)
		writer.Start()
		sinks = append(sinks, writer)
		reg.Describe("bellwether_db_events_written", "Events saved to the database.")
		reg.Describe("bellwether_db_events_failed", "Events lost because the database kept failing.")
		reg.Describe("bellwether_db_events_dropped", "Events lost because the database writer's buffer was full.")
		reg.Gauge("bellwether_db_events_written", writer.Written)
		reg.Gauge("bellwether_db_events_failed", writer.Failed)
		reg.Gauge("bellwether_db_events_dropped", writer.Dropped)
	}
	if cfg.DatabaseURL != "" {
		up := int64(0)
		if st != nil {
			up = 1
		}
		reg.Describe("bellwether_database_up", "1 if the database was connected at startup.")
		reg.Gauge("bellwether_database_up", func() int64 { return up })
	}

	bus := events.NewBus(cfg.EventBuffer, sinks...)
	bus.Start()

	grd := guard.New(guard.Options{
		Limits:        cfg.Limits,
		LoopThreshold: cfg.LoopThreshold,
		Cooldown:      cfg.LoopCooldown,
		MaxConcurrent: cfg.MaxConcurrent,
	})
	restoreSpend(st, grd, logger) // before any traffic is accepted
	logger.Info("guard rails active", "loop_threshold", cfg.LoopThreshold,
		"loop_cooldown", cfg.LoopCooldown.String(), "max_concurrent", cfg.MaxConcurrent)
	var slack *notify.Slack
	if cfg.SlackWebhookURL != "" {
		slack = notify.NewSlack(cfg.SlackWebhookURL, 100, logger)
		slack.Start()
		reg.Describe("bellwether_slack_alerts_sent", "Slack messages delivered.")
		reg.Describe("bellwether_slack_alerts_failed", "Slack messages that could not be delivered.")
		reg.Describe("bellwether_slack_alerts_dropped", "Slack messages dropped because the queue was full.")
		reg.Gauge("bellwether_slack_alerts_sent", slack.Sent)
		reg.Gauge("bellwether_slack_alerts_failed", slack.Failed)
		reg.Gauge("bellwether_slack_alerts_dropped", slack.Dropped)
		logger.Info("slack alerts enabled")
	} else {
		logger.Info("slack alerts disabled (BELLWETHER_SLACK_WEBHOOK_URL not set)")
	}

	// Explain: save every incident and, when an Anthropic key is set, write a
	// postmortem. Needs the database, because it reads the run's recorded calls.
	var explainer *explain.Worker
	if st != nil {
		// Leave author as a nil interface when there is no key. Assigning a nil
		// *postmortem.Claude would make it a non-nil interface holding nil.
		var author explain.Author
		if cfg.AnthropicAPIKey != "" {
			author = postmortem.NewClaude(cfg.AnthropicAPIKey, cfg.PostmortemModel)
		}
		var post func(guard.Incident, string) bool
		if slack != nil {
			post = slack.NotifyPostmortem
		}
		explainer = explain.New(st, author, post, explain.Options{}, logger)
		explainer.Start()
		reg.Describe("bellwether_incidents_processed", "Incidents saved by the explain worker.")
		reg.Describe("bellwether_postmortems_written", "Postmortems written.")
		reg.Describe("bellwether_postmortems_failed", "Postmortems that could not be written.")
		reg.Describe("bellwether_incidents_dropped", "Incidents dropped because the explain queue was full.")
		reg.Gauge("bellwether_incidents_processed", explainer.Processed)
		reg.Gauge("bellwether_postmortems_written", explainer.Postmortems)
		reg.Gauge("bellwether_postmortems_failed", explainer.Failed)
		reg.Gauge("bellwether_incidents_dropped", explainer.Dropped)
		if author != nil {
			logger.Info("postmortems enabled", "model", cfg.PostmortemModel)
		} else {
			logger.Info("postmortems disabled (BELLWETHER_ANTHROPIC_API_KEY not set): incidents are still saved")
		}
	} else if cfg.AnthropicAPIKey != "" {
		logger.Warn("postmortems need the database: BELLWETHER_ANTHROPIC_API_KEY is ignored")
	}

	// The instant alert goes out first; the postmortem follows when it is ready.
	var onIncident func(guard.Incident)
	if slack != nil || explainer != nil {
		onIncident = func(inc guard.Incident) {
			if slack != nil {
				slack.Notify(inc)
			}
			if explainer != nil {
				explainer.Submit(inc)
			}
		}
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

	// The read-only API and dashboard run on their own port. Live status needs
	// no database; incidents and usage do.
	var apiSrv *http.Server
	if cfg.APIListen != "" {
		// Pass the store only when there is one: a nil *store.Store inside the
		// interface would look non-nil to the API and crash on first use.
		var apiStore api.Store
		if st != nil {
			apiStore = st
		} else {
			logger.Info("dashboard history is off without a database (BELLWETHER_DATABASE_URL); live status still works")
		}
		apiSrv = &http.Server{
			Addr: cfg.APIListen,
			Handler: api.New(api.Options{
				Store:         apiStore,
				Guard:         grd,
				Static:        dashboard.Handler(),
				Auth:          auth.NewReadStore(readKeys),
				AuthDisabled:  cfg.AuthDisabled,
				AllowedOrigin: cfg.APIAllowedOrigin,
				Logger:        logger,
			}),
			ReadHeaderTimeout: 5 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    16 << 10,
		}
	}

	errc := make(chan error, 3)
	go func() {
		logger.Info("gateway listening", "addr", cfg.Listen, "version", version)
		errc <- main.ListenAndServe()
	}()
	go func() {
		logger.Info("admin listening", "addr", cfg.AdminListen)
		errc <- admin.ListenAndServe()
	}()

	if apiSrv != nil {
		go func() {
			logger.Info("api listening", "addr", cfg.APIListen)
			errc <- apiSrv.ListenAndServe()
		}()
	}

	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-stop.Done():
	}

	// Shut down in the order data flows, so nothing is lost on the way:
	// stop calls -> event queue -> database writer -> explain worker (reads the
	// saved events) -> Slack (carries its last messages) -> database.
	logger.Info("shutting down: finishing in-flight calls")
	close(shuttingDown)
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	_ = main.Shutdown(ctx) // no new calls, so no new incidents or events after this
	if apiSrv != nil {
		_ = apiSrv.Shutdown(ctx)
	}
	bus.Close(ctx)
	if writer != nil {
		writer.Close(ctx)
	}
	if explainer != nil {
		explainer.Close(ctx)
	}
	if slack != nil {
		slack.Close(ctx)
	}
	if st != nil {
		_ = st.Close()
	}
	_ = admin.Shutdown(ctx)
	return nil
}
