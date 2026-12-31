// Command server serves the scheduler HTTP API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	_ "time/tzdata" // zones work in the minimal image

	"github.com/arunav25/scheduler-agent/internal/agent"
	"github.com/arunav25/scheduler-agent/internal/calendar"
	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/llm"
	"github.com/arunav25/scheduler-agent/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	startupTimeout = 30 * time.Second
	shutdownGrace  = 10 * time.Second
)

func main() {
	healthcheckFlag := flag.Bool("healthcheck", false, "probe GET /health on 127.0.0.1:$PORT and exit")
	flag.Parse()

	if *healthcheckFlag {
		port := 8080
		if p := os.Getenv("PORT"); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil {
				fmt.Fprintln(os.Stderr, "PORT must be 1-65535")
				os.Exit(1)
			}
			port = n
		}
		if err := healthcheck(port); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if os.Getenv("SCHEDULER_TIMEZONE") == "" {
		log.Warn("SCHEDULER_TIMEZONE is not set, using UTC")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, log); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// run opens the database, migrates it and serves until ctx ends.
func run(ctx context.Context, cfg Config, log *slog.Logger) error {
	startCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	pool, err := openAndMigrate(startCtx, cfg.DatabaseURL)
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := recoverChanges(ctx, cfg, pool, clock.Real{}, log); err != nil {
		return err
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	pc := pool.Config().ConnConfig
	log.Info("server starting", "host", cfg.Host, "port", cfg.Port, "fakes", cfg.Fakes,
		"db_host", pc.Host, "db_name", pc.Database)
	return serve(ctx, ln, newHandler(log, clock.Real{}), shutdownGrace)
}

// recoverChanges finishes approved changes whose write was interrupted. The
// calendar is local Postgres, with or without fakes; fakes select the scripted
// model. There is no real model yet, and recovery never calls one.
func recoverChanges(ctx context.Context, cfg Config, pool *pgxpool.Pool, clk clock.Clock, log *slog.Logger) error {
	var model llm.Model
	if cfg.Fakes {
		model = llm.NewScripted()
	}
	a := agent.New(agent.Agent{Model: model, Calendar: calendar.NewLocal(pool), Clock: clk,
		Store: store.New(pool, clk), Log: log, Zone: cfg.Zone, WorkHours: cfg.WorkHours, WorkDays: cfg.WorkDays})
	rctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	if err := a.Recover(rctx); err != nil {
		return fmt.Errorf("recover approved changes: %w", err)
	}
	return nil
}

func openAndMigrate(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := store.Open(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := store.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// serve runs h on ln until ctx ends, then lets requests in progress finish
// for up to grace. A clean shutdown returns nil.
func serve(ctx context.Context, ln net.Listener, h http.Handler, grace time.Duration) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newHandler(log *slog.Logger, clk clock.Clock) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return logRequests(log, clk, mux)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// logRequests logs one INFO line per request: no headers, no bodies.
func logRequests(log *slog.Logger, clk clock.Clock, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := clk.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", clk.Now().Sub(start).Milliseconds())
	})
}

// healthcheck probes the local server. The image has no curl.
func healthcheck(port int) error {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/health")
	if err != nil {
		return errors.New("healthcheck failed: server not reachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck failed: status %d", resp.StatusCode)
	}
	return nil
}
