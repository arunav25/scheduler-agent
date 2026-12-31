package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

const secret = "s3cr3tpw"

func TestLoadConfig(t *testing.T) {
	dbURL := "postgres://u:" + secret + "@localhost:5432/db"
	const key = "sk-test-not-a-real-key"
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
		want    Config
	}{
		{"defaults", map[string]string{"DATABASE_URL": dbURL, "ANTHROPIC_API_KEY": " " + key + " "}, "",
			Config{Host: "127.0.0.1", Port: 8080, DatabaseURL: dbURL, AnthropicKey: key, AnthropicModel: "claude-opus-5-6", Zone: "UTC", WorkHours: "09:00-17:00", WorkDays: "mon-fri", DBMaxConns: 20, MaxRuns: 8, MaxStreams: 16}},
		{"all set", map[string]string{"DATABASE_URL": dbURL, "HOST": "0.0.0.0", "PORT": "9000", "SCHEDULER_FAKES": "1", "ANTHROPIC_API_KEY": key, "API_TOKEN": " tok ", "ALLOWED_HOSTS": "a.test"}, "",
			Config{Host: "0.0.0.0", Port: 9000, DatabaseURL: dbURL, Fakes: true, Zone: "UTC", WorkHours: "09:00-17:00", WorkDays: "mon-fri",
				APIToken: "tok", AllowedHosts: "a.test", DBMaxConns: 20, MaxRuns: 8, MaxStreams: 16}},
		{"agent settings", map[string]string{"DATABASE_URL": dbURL, "ANTHROPIC_API_KEY": key, "ANTHROPIC_MODEL": "claude-test", "SCHEDULER_TIMEZONE": "Europe/London", "SCHEDULER_WORK_HOURS": "08:30-18:00", "SCHEDULER_WORK_DAYS": "mon,wed-fri"}, "",
			Config{Host: "127.0.0.1", Port: 8080, DatabaseURL: dbURL, AnthropicKey: key, AnthropicModel: "claude-test", Zone: "Europe/London", WorkHours: "08:30-18:00", WorkDays: "mon,wed-fri", DBMaxConns: 20, MaxRuns: 8, MaxStreams: 16}},
		{"no key and no fakes", map[string]string{"DATABASE_URL": dbURL}, "ANTHROPIC_API_KEY is required. Set it, or set SCHEDULER_FAKES=1 for the demo model.", Config{}},
		{"bad timezone", map[string]string{"DATABASE_URL": dbURL, "ANTHROPIC_API_KEY": key, "SCHEDULER_TIMEZONE": "Local"}, "SCHEDULER_TIMEZONE must be an IANA zone name", Config{}},
		{"bad work hours", map[string]string{"DATABASE_URL": dbURL, "SCHEDULER_WORK_HOURS": "17:00-09:00"}, "SCHEDULER_WORK_HOURS must look like 09:00-17:00", Config{}},
		{"missing database url", map[string]string{}, "DATABASE_URL is required", Config{}},
		{"invalid database url", map[string]string{"DATABASE_URL": "postgres://u:" + secret + "@host:notaport/db"}, "DATABASE_URL is invalid", Config{}},
		{"bad port", map[string]string{"DATABASE_URL": dbURL, "PORT": "70000"}, "PORT must be 1-65535", Config{}},
		{"public host without token", map[string]string{"DATABASE_URL": dbURL, "HOST": "0.0.0.0", "API_TOKEN": "  "}, "API_TOKEN is required when HOST is not a loopback address", Config{}},
		{"small pool", map[string]string{"DATABASE_URL": dbURL, "MAX_RUNS": "10"}, "DB_MAX_CONNS must be at least 2*MAX_RUNS+2", Config{}},
		{"google", map[string]string{"DATABASE_URL": dbURL, "SCHEDULER_FAKES": "1", "CALENDAR": "google", "GOOGLE_CALENDAR_ID": "test@group", "GOOGLE_SEND_UPDATES": "all", "GOOGLE_TOKEN_FILE": "/t.json"}, "",
			Config{Host: "127.0.0.1", Port: 8080, DatabaseURL: dbURL, Fakes: true, Zone: "UTC", WorkHours: "09:00-17:00", WorkDays: "mon-fri", DBMaxConns: 20, MaxRuns: 8, MaxStreams: 16,
				Calendar: "google", GoogleCalendar: "test@group", GoogleUpdates: "all", GoogleTokenFile: "/t.json"}},
		{"bad calendar", map[string]string{"DATABASE_URL": dbURL, "CALENDAR": "outlook"}, "CALENDAR must be local or google", Config{}},
		{"bad fakes", map[string]string{"DATABASE_URL": dbURL, "SCHEDULER_FAKES": "true"}, "SCHEDULER_FAKES must be 1, 0 or unset", Config{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadConfig(func(k string) string { return tc.env[k] })
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), key) {
					t.Fatal("error leaks a secret")
				}
				return
			}
			want := tc.want
			for _, d := range []struct {
				dst *string
				v   string
			}{{&want.Calendar, "local"}, {&want.GoogleCalendar, "primary"}, {&want.GoogleUpdates, "none"},
				{&want.GoogleCredsFile, "google/credentials.json"}, {&want.GoogleTokenFile, "google/token.json"}} {
				if *d.dst == "" {
					*d.dst = d.v
				}
			}
			if err != nil || got != want {
				t.Fatalf("got %+v, %v; want %+v", got, err, want)
			}
		})
	}
}

func TestGracefulShutdown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, ln, h, 5*time.Second, nil, nil) }()

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			got <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- result{string(b), err}
	}()

	<-started
	cancel() // like SIGTERM
	select {
	case err := <-served:
		t.Fatalf("serve returned %v while a request was in progress", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if r := <-got; r.err != nil || r.body != "done" {
		t.Fatalf("in-flight request: %q, %v", r.body, r.err)
	}
	if err := <-served; err != nil {
		t.Fatalf("serve = %v, want nil", err)
	}
}
