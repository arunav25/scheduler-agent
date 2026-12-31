package main

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/arunav25/scheduler-agent/internal/agent"
	"github.com/arunav25/scheduler-agent/internal/llm"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Config holds the server settings. It has no String method on purpose:
// DatabaseURL holds a password and the struct must never be logged whole.
type Config struct {
	Host        string
	Port        int
	DatabaseURL string
	Fakes       bool
	// The key is a secret; Config has no String method, so it is never logged.
	AnthropicKey   string // set only when Fakes is false
	AnthropicModel string // set only when Fakes is false
	Zone           string // IANA name, default UTC
	WorkHours      string // HH:MM-HH:MM
	WorkDays       string // for example mon-fri

	// Calendar is "local" (Postgres, the default) or "google". The Google
	// fields are used only for "google". The files hold secrets: never log them.
	Calendar        string
	GoogleCalendar  string // calendar id, default primary
	GoogleCredsFile string
	GoogleTokenFile string
	GoogleUpdates   string // none or all

	WhisperURL string // base URL of the whisper server; empty means voice is off

	APIToken     string // bearer token; empty means no authentication (loopback only)
	AllowedHosts string // extra Host names, comma-separated
	DBMaxConns   int
	MaxRuns      int // runs driven at the same time
	MaxStreams   int // open event streams
}

// loadConfig reads settings through getenv. Errors name the setting only
// and never echo its value.
func loadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{Host: "127.0.0.1", Port: 8080, Zone: agent.DefaultZone,
		WorkHours: agent.DefaultWorkHours, WorkDays: agent.DefaultWorkDays,
		DBMaxConns: 20, MaxRuns: 8, MaxStreams: 16}
	if h := getenv("HOST"); h != "" {
		cfg.Host = h
	}
	if p := getenv("PORT"); p != "" {
		n, err := parsePort(p)
		if err != nil {
			return Config{}, err
		}
		cfg.Port = n
	}
	cfg.Calendar, cfg.GoogleCalendar, cfg.GoogleUpdates = "local", "primary", "none"
	cfg.GoogleCredsFile, cfg.GoogleTokenFile = "google/credentials.json", "google/token.json"
	switch c := getenv("CALENDAR"); c {
	case "", "local":
	case "google":
		cfg.Calendar = c
	default:
		return Config{}, errors.New("CALENDAR must be local or google")
	}
	if v := strings.TrimSpace(getenv("GOOGLE_CALENDAR_ID")); v != "" {
		cfg.GoogleCalendar = v
	}
	if v := getenv("GOOGLE_CREDENTIALS_FILE"); v != "" {
		cfg.GoogleCredsFile = v
	}
	if v := getenv("GOOGLE_TOKEN_FILE"); v != "" {
		cfg.GoogleTokenFile = v
	}
	switch u := getenv("GOOGLE_SEND_UPDATES"); u {
	case "", "none":
	case "all":
		cfg.GoogleUpdates = u
	default:
		return Config{}, errors.New("GOOGLE_SEND_UPDATES must be none or all")
	}
	cfg.APIToken = strings.TrimSpace(getenv("API_TOKEN"))
	cfg.AllowedHosts = getenv("ALLOWED_HOSTS")
	if u := strings.TrimSpace(getenv("WHISPER_URL")); u != "" {
		if p, err := url.Parse(u); err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return Config{}, errors.New("WHISPER_URL must be an http or https URL")
		}
		cfg.WhisperURL = u
	}
	if cfg.APIToken == "" && !loopbackHost(cfg.Host) {
		return Config{}, errors.New("API_TOKEN is required when HOST is not a loopback address")
	}
	for _, v := range []struct {
		name string
		dst  *int
	}{{"DB_MAX_CONNS", &cfg.DBMaxConns}, {"MAX_RUNS", &cfg.MaxRuns}, {"MAX_STREAMS", &cfg.MaxStreams}} {
		if s := getenv(v.name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > 1000 {
				return Config{}, errors.New(v.name + " must be 1-1000")
			}
			*v.dst = n
		}
	}
	if cfg.DBMaxConns < 2*cfg.MaxRuns+2 {
		return Config{}, errors.New("DB_MAX_CONNS must be at least 2*MAX_RUNS+2")
	}
	cfg.DatabaseURL = getenv("DATABASE_URL")
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required")
	}
	if _, err := pgxpool.ParseConfig(cfg.DatabaseURL); err != nil {
		return Config{}, errors.New("DATABASE_URL is invalid") // parse error dropped: it can contain the URL
	}
	switch getenv("SCHEDULER_FAKES") {
	case "", "0":
	case "1":
		cfg.Fakes = true // the key is ignored
	default:
		return Config{}, errors.New("SCHEDULER_FAKES must be 1, 0 or unset")
	}
	if z := getenv("SCHEDULER_TIMEZONE"); z != "" {
		if _, err := agent.LoadZone(z); err != nil {
			return Config{}, errors.New("SCHEDULER_TIMEZONE must be an IANA zone name")
		}
		cfg.Zone = z
	}
	if h := getenv("SCHEDULER_WORK_HOURS"); h != "" {
		if _, _, err := agent.ParseWorkHours(h); err != nil {
			return Config{}, errors.New("SCHEDULER_WORK_HOURS must look like 09:00-17:00")
		}
		cfg.WorkHours = h
	}
	if d := getenv("SCHEDULER_WORK_DAYS"); d != "" {
		if _, err := agent.ParseWorkDays(d); err != nil {
			return Config{}, errors.New("SCHEDULER_WORK_DAYS must look like mon-fri or mon,wed")
		}
		cfg.WorkDays = d
	}
	if !cfg.Fakes {
		if cfg.AnthropicKey = strings.TrimSpace(getenv("ANTHROPIC_API_KEY")); cfg.AnthropicKey == "" {
			return Config{}, errors.New("ANTHROPIC_API_KEY is required. Set it, or set SCHEDULER_FAKES=1 for the demo model.")
		}
		if cfg.AnthropicModel = strings.TrimSpace(getenv("ANTHROPIC_MODEL")); cfg.AnthropicModel == "" {
			cfg.AnthropicModel = llm.DefaultModel
		}
	}
	return cfg, nil
}

func parsePort(p string) (int, error) {
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return 0, errors.New("PORT must be 1-65535")
	}
	return n, nil
}

// loopbackHost reports whether host is localhost or a loopback IP address.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
