// Command server serves the scheduler HTTP API.
package main

import (
	"context"
	"crypto/sha256"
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
	"github.com/arunav25/scheduler-agent/internal/calendar/googleauth"
	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/llm"
	"github.com/arunav25/scheduler-agent/internal/store"
	"github.com/arunav25/scheduler-agent/internal/voice"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	startupTimeout = 30 * time.Second
	shutdownGrace  = 10 * time.Second
	sweepEvery     = time.Minute
)

func main() {
	healthcheckFlag := flag.Bool("healthcheck", false, "probe GET /health on 127.0.0.1:$PORT and exit")
	flag.Parse()

	if *healthcheckFlag {
		port := 8080
		if p := os.Getenv("PORT"); p != "" {
			n, err := parsePort(p)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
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
	pool, err := openAndMigrate(startCtx, cfg.DatabaseURL, int32(cfg.DBMaxConns))
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	var model llm.Model
	if cfg.Fakes {
		model = llm.NewDemo()
	} else {
		model = llm.NewAnthropic(llm.AnthropicConfig{APIKey: cfg.AnthropicKey, Model: cfg.AnthropicModel})
	}
	srv := newServer(ctx, cfg, clock.Real{}, model, pool, log)
	pc := pool.Config().ConnConfig
	log.Info("server starting", "host", cfg.Host, "port", cfg.Port, "fakes", cfg.Fakes, "model", model.Name(),
		"calendar", cfg.Calendar, "auth", srv.useAuth, "db_host", pc.Host, "db_name", pc.Database)

	// Listening comes first: a slow calendar must not delay /health. The sweep
	// finishes approved drafts and resumes unfinished runs, then repeats.
	go srv.mgr.Loop(ctx, sweepEvery)
	return serve(ctx, ln, srv.handler(), shutdownGrace, func() { close(srv.done) }, srv.mgr.Shutdown)
}

// newServer wires the store, the agent and the run manager. The calendar is
// local, stored in Postgres, with or without fakes. A nil model means there is
// none yet: posting a message answers 503.
func newServer(ctx context.Context, cfg Config, clk clock.Clock, model llm.Model, pool *pgxpool.Pool, log *slog.Logger) *server {
	h := newHub()
	st := store.New(pool, clk)
	st.OnChange = h.notify
	a := agent.New(agent.Agent{Model: model, Calendar: newCalendar(cfg, pool, log), Clock: clk,
		Store: st, Log: log, Zone: cfg.Zone, WorkHours: cfg.WorkHours, WorkDays: cfg.WorkDays})
	s := &server{log: log, clk: clk, store: st, agent: a, hub: h, ping: pool.Ping, hasModel: model != nil, zone: cfg.Zone, modelName: modelName(model),
		hosts: hostSet(cfg.AllowedHosts), streams: make(chan struct{}, cfg.MaxStreams), done: make(chan struct{}),
		poll: 2 * time.Second, keepalive: 15 * time.Second, voiceSlot: make(chan struct{}, 1)}
	if cfg.WhisperURL != "" {
		s.voice = voice.NewWhisper(cfg.WhisperURL)
	}
	if cfg.APIToken != "" {
		s.useAuth, s.token = true, sha256.Sum256([]byte(cfg.APIToken))
	}
	s.mgr = newManager(ctx, a, st, log, model != nil, cfg.MaxRuns)
	return s
}

// newCalendar picks the calendar. Google needs no token at start: the token
// loads at the first call, so the server boots and /health answers before
// anyone has signed in.
func newCalendar(cfg Config, pool *pgxpool.Pool, log *slog.Logger) calendar.Calendar {
	if cfg.Calendar != "google" {
		return calendar.NewLocal(pool)
	}
	tok := googleauth.NewTokenFunc(cfg.GoogleCredsFile, cfg.GoogleTokenFile, log)
	if _, err := tok(context.Background()); err != nil {
		log.Warn("google calendar not signed in: run make google-login")
	}
	return calendar.NewGoogle(calendar.GoogleConfig{CalendarID: cfg.GoogleCalendar, SendUpdates: cfg.GoogleUpdates}, pool, tok)
}

func openAndMigrate(ctx context.Context, url string, maxConns int32) (*pgxpool.Pool, error) {
	pool, err := store.OpenSized(ctx, url, maxConns)
	if err != nil {
		return nil, err
	}
	if err := store.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// serve runs h on ln until ctx ends. Then it calls stopStreams, lets requests
// in progress finish, and calls drain, all within grace together. A clean
// shutdown returns nil.
func serve(ctx context.Context, ln net.Listener, h http.Handler, grace time.Duration, stopStreams func(), drain func(context.Context)) error {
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
	if stopStreams != nil {
		stopStreams()
	}
	err := srv.Shutdown(shutCtx)
	if drain != nil {
		drain(shutCtx)
	}
	if err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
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

func modelName(m llm.Model) string {
	if m == nil {
		return ""
	}
	return m.Name()
}
