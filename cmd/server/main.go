// Command server runs the Unified Service Scheduler API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"keyloop-scheduler/api"
	"keyloop-scheduler/internal/booking"
	httpapi "keyloop-scheduler/internal/http"
	"keyloop-scheduler/internal/observability"
	"keyloop-scheduler/internal/store"
	"keyloop-scheduler/migrations"
	"keyloop-scheduler/web"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var level slog.Level
	if err := level.UnmarshalText([]byte(env("LOG_LEVEL", "info"))); err != nil {
		return err
	}
	log := observability.NewLogger(os.Stdout, level)
	slog.SetDefault(log)

	dbURL := env("DATABASE_URL", "postgres://scheduler:scheduler@localhost:55432/scheduler?sslmode=disable")

	// Migrations at startup suit a single instance; in production this is a separate job (D18).
	if env("MIGRATE_ON_START", "true") == "true" {
		if err := migrations.Up(ctx, dbURL); err != nil {
			return err
		}
		log.Info("migrations applied")
	}

	shutdownTracing, err := observability.SetupTracing(ctx, env("OTEL_EXPORTER", "none"))
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	poolCfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return err
	}
	poolCfg.MaxConns = int32(envInt("DB_MAX_CONNS", 20))
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	metrics := observability.NewMetrics()
	metrics.RegisterPool(pool)

	st := store.New(pool)
	if dealerships, err := st.ListDealerships(ctx); err == nil {
		ids := make([]string, len(dealerships))
		for i, d := range dealerships {
			ids[i] = d.ID
		}
		metrics.InitDealerships(ids)
	} else {
		log.Warn("could not pre-initialise per-dealership metrics", "error", err)
	}

	cfg := booking.DefaultConfig()
	cfg.BookingHorizon = time.Duration(envInt("BOOKING_HORIZON_DAYS", 90)) * 24 * time.Hour
	cfg.SuggestionHorizon = time.Duration(envInt("SUGGESTION_HORIZON_DAYS", 7)) * 24 * time.Hour
	cfg.SuggestionCount = envInt("SUGGESTION_COUNT", 3)
	cfg.MaxAttempts = envInt("BOOKING_MAX_ATTEMPTS", 5)

	svc := booking.New(st, booking.WithConfig(cfg), booking.WithObserver(metrics), booking.WithLogger(log))
	srv := httpapi.New(httpapi.Config{
		Service: svc, DB: pool, Metrics: metrics, Logger: log,
		RequestTimeout: time.Duration(envInt("REQUEST_TIMEOUT_SECONDS", 10)) * time.Second,
		OpenAPI:        api.Spec, Demo: web.Demo(),
	})

	httpServer := &http.Server{
		Addr:              ":" + env("PORT", "8080"),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", httpServer.Addr)
		if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	// Graceful shutdown: stop accepting, let in-flight requests finish, then close the pool (D18).
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		slog.Warn("ignoring invalid integer env var", "key", key, "value", v)
	}
	return def
}
