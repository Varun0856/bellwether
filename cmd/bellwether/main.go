// Command bellwether runs the Bellwether gateway.
//
//	bellwether              run the gateway
//	bellwether keygen       create a gateway API key and print its hash
//	bellwether keygen read  create a read-only key for the dashboard API
//	bellwether test-alert   send a sample alert to every configured alert channel
//	bellwether check        validate the settings and say what will be on
//	bellwether demo         run a self-contained demo with a fake provider
//	bellwether healthcheck  exit 0 if a running gateway is healthy (for Docker)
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

	"github.com/Varun0856/bellwether/internal/api"
	"github.com/Varun0856/bellwether/internal/auth"
	"github.com/Varun0856/bellwether/internal/config"
	"github.com/Varun0856/bellwether/internal/dashboard"
	"github.com/Varun0856/bellwether/internal/dbwatch"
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
		case "selftest":
			selftestMain()
			return
		case "check":
			checkMain()
			return
		case "version", "--version":
			fmt.Println("bellwether", version)
			return
		case "serve":
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q (try: keygen, check, demo, selftest, test-alert, healthcheck, version)\n", os.Args[1])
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
	set := alertChannels(cfg, 1, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if len(set) == 0 {
		fmt.Fprintln(os.Stderr, "error: no alert channel is set (BELLWETHER_SLACK_WEBHOOK_URL, BELLWETHER_TEAMS_WEBHOOK_URL or BELLWETHER_WEBHOOK_URL)")
		os.Exit(1)
	}
	for _, h := range set {
		h.Start()
	}
	set.Notify(guard.Incident{
		Reason:  guard.ReasonBudget,
		Project: "test",
		Key:     "test",
		Detail:  "this is a test alert from bellwether test-alert",
		Time:    time.Now(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	set.Close(ctx)

	failed := false
	for _, h := range set {
		if h.Sent() == 1 {
			fmt.Printf("test alert sent to %s: check it arrived\n", h.Name())
		} else {
			fmt.Fprintf(os.Stderr, "error: the alert to %s was not delivered (see the warning above)\n", h.Name())
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

// alertChannels builds one notifier for each configured destination.
func alertChannels(cfg *config.Config, buffer int, logger *slog.Logger) notify.Set {
	var set notify.Set
	if cfg.SlackWebhookURL != "" {
		set = append(set, notify.NewSlack(cfg.SlackWebhookURL, buffer, logger))
	}
	if cfg.TeamsWebhookURL != "" {
		set = append(set, notify.NewTeams(cfg.TeamsWebhookURL, buffer, logger))
	}
	if cfg.WebhookURL != "" {
		set = append(set, notify.NewWebhook(cfg.WebhookURL, cfg.WebhookSecret, buffer, logger))
	}
	return set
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

// connectStore prepares the database connection. Without BELLWETHER_REQUIRE_DATABASE
// it never fails because the database is down: the gateway starts anyway and the
// database watcher keeps trying in the background. With it set, the database must
// answer and migrate at startup, or the gateway refuses to start.
func connectStore(cfg *config.Config, logger *slog.Logger) (*store.Store, error) {
	if cfg.DatabaseURL == "" {
		logger.Info("persistence disabled (BELLWETHER_DATABASE_URL not set): history and budgets are lost on restart")
		return nil, nil
	}
	if cfg.RequireDatabase {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		st, err := store.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, fmt.Errorf("database: %w", err)
		}
		if err := st.Migrate(ctx); err != nil {
			_ = st.Close()
			return nil, fmt.Errorf("database: %w", err)
		}
		return st, nil
	}
	st, err := store.New(cfg.DatabaseURL) // does not connect yet
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	return st, nil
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
	gwKeys := auth.NewStore(keys)
	var reloaders []*auth.Reloader
	if cfg.KeysFile != "" {
		rl := &auth.Reloader{Store: gwKeys, Static: keys, Path: cfg.KeysFile, Log: logger}
		if err := rl.Load(); err != nil {
			return fmt.Errorf("BELLWETHER_KEYS_FILE: %w", err)
		}
		reloaders = append(reloaders, rl)
	}
	if err := cfg.SetKeys(gwKeys.Snapshot()); err != nil {
		return err
	}

	readKeys, err := auth.ParseKeys(os.Getenv("BELLWETHER_READ_KEYS"))
	if err != nil {
		return fmt.Errorf("BELLWETHER_READ_KEYS: %w", err)
	}
	readStore := auth.NewReadStore(readKeys)
	if cfg.ReadKeysFile != "" {
		rl := &auth.Reloader{Store: readStore, Static: readKeys, Path: cfg.ReadKeysFile, Log: logger}
		if err := rl.Load(); err != nil {
			return fmt.Errorf("BELLWETHER_READ_KEYS_FILE: %w", err)
		}
		reloaders = append(reloaders, rl)
	}
	if cfg.APIListen != "" && !cfg.AuthDisabled && readStore.Len() == 0 {
		return errors.New("BELLWETHER_API_LISTEN is set but there are no read keys: run `bellwether keygen read` and set BELLWETHER_READ_KEYS or BELLWETHER_READ_KEYS_FILE")
	}
	gwLimiter := auth.NewFailureLimiter(cfg.AuthFailLimit, time.Minute)
	apiLimiter := auth.NewFailureLimiter(cfg.AuthFailLimit, time.Minute)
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
	bus := events.NewBus(cfg.EventBuffer, sinks...)
	bus.Start()

	// watcher keeps the database healthy; it is created below, once the store
	// exists, and read here through closures that only run after startup.
	var watcher *dbwatch.Watcher
	grd := guard.New(guard.Options{
		Limits:        cfg.Limits,
		LoopThreshold: cfg.LoopThreshold,
		Cooldown:      cfg.LoopCooldown,
		MaxConcurrent: cfg.MaxConcurrent,
		Observe:       cfg.Observe,
		WarnPercents:  cfg.BudgetWarnPercents,
		FailClosed:    cfg.BudgetFailClosed,
		// With no database there is nothing to load, so spend is always "known".
		SpendKnown: func() bool { return watcher == nil || watcher.Restored() },
	})
	if cfg.Observe {
		logger.Warn("observe mode: incidents are detected and alerted but NO call is blocked (BELLWETHER_MODE=observe)")
	}
	if cfg.BudgetFailClosed && st == nil {
		logger.Warn("BELLWETHER_BUDGET_FAIL_MODE=closed has no effect without a database")
	}

	// Background jobs share one context that ends when shutdown begins.
	bg, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()

	startKeyReloaders(bg, reg, reloaders)
	reg.Describe("bellwether_auth_rate_limited", "Wrong-key requests answered 429 because one address sent too many.")
	reg.Gauge("bellwether_auth_rate_limited", func() int64 { return gwLimiter.Limited() + apiLimiter.Limited() })

	if st != nil {
		// Keeps the database link healthy without ever blocking traffic. The
		// first check runs now, so a healthy database restores today's spend
		// before any call is accepted; if it is down, the watcher retries.
		watcher = dbwatch.New(st, grd, dbwatch.Options{Started: time.Now(), Logger: logger})
		first, cancelFirst := context.WithTimeout(context.Background(), 15*time.Second)
		_ = watcher.Step(first) // failure is logged by the watcher
		cancelFirst()
		go watcher.Run(bg)

		reg.Describe("bellwether_database_up", "1 if the last database check succeeded.")
		reg.Describe("bellwether_database_outages", "Times the database stopped answering after working.")
		reg.Gauge("bellwether_database_up", func() int64 {
			if watcher.Up() {
				return 1
			}
			return 0
		})
		reg.Gauge("bellwether_database_outages", watcher.Outages)

		// Delete old rows so the database does not grow forever. It waits until
		// the database is set up.
		retention := &store.Retention{DB: st, Events: cfg.EventsRetention, Incidents: cfg.IncidentsRetention, Log: logger}
		reg.Describe("bellwether_retention_events_deleted", "Old call records deleted by the retention job.")
		reg.Describe("bellwether_retention_failures", "Retention passes that failed.")
		reg.Gauge("bellwether_retention_events_deleted", retention.EventsDeleted)
		reg.Gauge("bellwether_retention_failures", retention.Failures)
		go func() {
			for !watcher.Ready() {
				select {
				case <-bg.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
			retention.Run(bg)
		}()
		logger.Info("retention", "events", cfg.EventsRetention.String(), "incidents", cfg.IncidentsRetention.String())
	}
	logger.Info("guard rails active", "loop_threshold", cfg.LoopThreshold,
		"loop_cooldown", cfg.LoopCooldown.String(), "max_concurrent", cfg.MaxConcurrent)

	alerts := alertChannels(cfg, 100, logger)
	for _, h := range alerts {
		h.Start()
		n := "bellwether_" + h.Name() + "_alerts_"
		reg.Describe(n+"sent", h.Name()+" messages delivered.")
		reg.Describe(n+"failed", h.Name()+" messages that could not be delivered.")
		reg.Describe(n+"dropped", h.Name()+" messages dropped because the queue was full.")
		reg.Gauge(n+"sent", h.Sent)
		reg.Gauge(n+"failed", h.Failed)
		reg.Gauge(n+"dropped", h.Dropped)
		logger.Info("alerts enabled", "channel", h.Name())
	}
	if len(alerts) == 0 {
		logger.Info("alerts disabled (set BELLWETHER_SLACK_WEBHOOK_URL, BELLWETHER_TEAMS_WEBHOOK_URL or BELLWETHER_WEBHOOK_URL)")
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
		if len(alerts) > 0 {
			post = alerts.NotifyPostmortem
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
	if len(alerts) > 0 || explainer != nil {
		onIncident = func(inc guard.Incident) {
			if len(alerts) > 0 {
				alerts.Notify(inc)
			}
			if explainer != nil {
				explainer.Submit(inc)
			}
		}
	}

	gw := gateway.New(gateway.Options{
		Upstreams:             cfg.Upstreams,
		Auth:                  gwKeys,
		AuthLimiter:           gwLimiter,
		ClientIPHeader:        cfg.ClientIPHeader,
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
				Store:  apiStore,
				Guard:  grd,
				Static: dashboard.Handler(),
				Demo:   demoControls,
				Auth:   readStore,
				Degraded: func() []string {
					var r []string
					switch {
					case cfg.DatabaseURL == "":
						r = append(r, "no_database")
					case watcher != nil && !watcher.Up():
						r = append(r, "database_down")
					}
					if watcher != nil && !watcher.Restored() {
						r = append(r, "spend_not_restored")
					}
					return r
				},
				Limiter:        apiLimiter,
				ClientIPHeader: cfg.ClientIPHeader,
				AuthDisabled:   cfg.AuthDisabled,
				AllowedOrigin:  cfg.APIAllowedOrigin,
				Logger:         logger,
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
	// saved events) -> alert channels (carry their last messages) -> database.
	logger.Info("shutting down: finishing in-flight calls")
	stopBackground()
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
	alerts.Close(ctx)
	if st != nil {
		_ = st.Close()
	}
	_ = admin.Shutdown(ctx)
	return nil
}
