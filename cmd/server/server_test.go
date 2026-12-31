package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arunav25/scheduler-agent/internal/clock"
)

const secret = "s3cr3tpw"

func TestLoadConfig(t *testing.T) {
	dbURL := "postgres://u:" + secret + "@localhost:5432/db"
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
		want    Config
	}{
		{"defaults", map[string]string{"DATABASE_URL": dbURL}, "",
			Config{Host: "127.0.0.1", Port: 8080, DatabaseURL: dbURL, Zone: "UTC", WorkHours: "09:00-17:00", WorkDays: "mon-fri"}},
		{"all set", map[string]string{"DATABASE_URL": dbURL, "HOST": "0.0.0.0", "PORT": "9000", "SCHEDULER_FAKES": "1"}, "",
			Config{Host: "0.0.0.0", Port: 9000, DatabaseURL: dbURL, Fakes: true, Zone: "UTC", WorkHours: "09:00-17:00", WorkDays: "mon-fri"}},
		{"agent settings", map[string]string{"DATABASE_URL": dbURL, "SCHEDULER_TIMEZONE": "Europe/London", "SCHEDULER_WORK_HOURS": "08:30-18:00", "SCHEDULER_WORK_DAYS": "mon,wed-fri"}, "",
			Config{Host: "127.0.0.1", Port: 8080, DatabaseURL: dbURL, Zone: "Europe/London", WorkHours: "08:30-18:00", WorkDays: "mon,wed-fri"}},
		{"bad timezone", map[string]string{"DATABASE_URL": dbURL, "SCHEDULER_TIMEZONE": "Local"}, "SCHEDULER_TIMEZONE must be an IANA zone name", Config{}},
		{"bad work hours", map[string]string{"DATABASE_URL": dbURL, "SCHEDULER_WORK_HOURS": "17:00-09:00"}, "SCHEDULER_WORK_HOURS must look like 09:00-17:00", Config{}},
		{"missing database url", map[string]string{}, "DATABASE_URL is required", Config{}},
		{"invalid database url", map[string]string{"DATABASE_URL": "postgres://u:" + secret + "@host:notaport/db"}, "DATABASE_URL is invalid", Config{}},
		{"bad port", map[string]string{"DATABASE_URL": dbURL, "PORT": "70000"}, "PORT must be 1-65535", Config{}},
		{"bad fakes", map[string]string{"DATABASE_URL": dbURL, "SCHEDULER_FAKES": "true"}, "SCHEDULER_FAKES must be 1 or unset", Config{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadConfig(func(k string) string { return tc.env[k] })
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatal("error leaks the password")
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestHealth(t *testing.T) {
	var logs bytes.Buffer
	h := newHandler(slog.New(slog.NewJSONHandler(&logs, nil)), clock.Real{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != 200 || rec.Body.String() != `{"status":"ok"}` || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("got %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/nope", nil))
	if rec.Code != 404 {
		t.Fatalf("unknown path status = %d, want 404", rec.Code)
	}
	if strings.Contains(logs.String(), `"level":"ERROR"`) {
		t.Fatalf("normal requests logged at ERROR: %s", logs.String())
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
	go func() { served <- serve(ctx, ln, h, 5*time.Second) }()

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
