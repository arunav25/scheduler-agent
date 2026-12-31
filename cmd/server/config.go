package main

import (
	"errors"
	"strconv"

	"github.com/arunav25/scheduler-agent/internal/agent"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Config holds the server settings. It has no String method on purpose:
// DatabaseURL holds a password and the struct must never be logged whole.
type Config struct {
	Host        string
	Port        int
	DatabaseURL string
	Fakes       bool
	Zone        string // IANA name, default UTC
	WorkHours   string // HH:MM-HH:MM
	WorkDays    string // for example mon-fri
}

// loadConfig reads settings through getenv. Errors name the setting only
// and never echo its value.
func loadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{Host: "127.0.0.1", Port: 8080, Zone: agent.DefaultZone,
		WorkHours: agent.DefaultWorkHours, WorkDays: agent.DefaultWorkDays}
	if h := getenv("HOST"); h != "" {
		cfg.Host = h
	}
	if p := getenv("PORT"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return Config{}, errors.New("PORT must be 1-65535")
		}
		cfg.Port = n
	}
	cfg.DatabaseURL = getenv("DATABASE_URL")
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required")
	}
	if _, err := pgxpool.ParseConfig(cfg.DatabaseURL); err != nil {
		return Config{}, errors.New("DATABASE_URL is invalid") // parse error dropped: it can contain the URL
	}
	switch getenv("SCHEDULER_FAKES") {
	case "":
	case "1":
		cfg.Fakes = true
	default:
		return Config{}, errors.New("SCHEDULER_FAKES must be 1 or unset")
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
	return cfg, nil
}
