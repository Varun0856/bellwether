// Command bellwether runs the Bellwether gateway.
//
//	bellwether            run the gateway
//	bellwether keygen     create an API key and print its hash
//	bellwether version    print the version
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
		case "version", "--version":
			fmt.Println("bellwether", version)
			return
		case "serve":
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q (try: keygen, version)\n", os.Args[1])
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
	_ = main.Shutdown(ctx)
	bus.Close(ctx)
	_ = admin.Shutdown(ctx)
	return nil
}
