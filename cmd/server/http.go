package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/arunav25/scheduler-agent/internal/agent"
	"github.com/arunav25/scheduler-agent/internal/clock"
	"github.com/arunav25/scheduler-agent/internal/store"
	"github.com/arunav25/scheduler-agent/internal/voice"
)

const (
	maxBody    = 64 << 10
	maxMessage = 4000
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// server holds what the handlers share.
type server struct {
	log       *slog.Logger
	clk       clock.Clock
	store     *store.Store
	agent     *agent.Agent
	mgr       *manager
	hub       *hub
	ping      func(context.Context) error
	hasModel  bool
	modelName string   // "demo" or the provider's model id
	zone      string   // IANA name the agent uses
	token     [32]byte // SHA-256 of the API token
	useAuth   bool
	hosts     map[string]bool
	voice     voice.Transcriber // nil: voice notes are off
	voiceSlot chan struct{}     // one transcription at a time

	streams   chan struct{} // slots for open event streams
	done      chan struct{} // closed at shutdown: streams end
	poll      time.Duration
	keepalive time.Duration
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /ready", s.ready)
	mux.HandleFunc("POST /threads", s.createThread)
	mux.HandleFunc("POST /transcriptions", s.transcribe)
	mux.HandleFunc("GET /threads/{id}", s.getThread)
	mux.HandleFunc("POST /threads/{id}/messages", s.postMessage)
	mux.HandleFunc("GET /threads/{id}/events", s.events)
	mux.HandleFunc("POST /drafts/{id}/approve", func(w http.ResponseWriter, r *http.Request) { s.decide(w, r, true) })
	mux.HandleFunc("POST /drafts/{id}/reject", func(w http.ResponseWriter, r *http.Request) { s.decide(w, r, false) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "There is no such route.")
	})
	return logRequests(s.log, s.clk, s.guard(mux))
}

// guard checks, in this order: Host, bearer token, Content-Type of POSTs. A
// web page cannot pass the Host and Content-Type checks, which matters because
// the default Docker token is public.
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hosts[hostName(r.Host)] {
			writeError(w, http.StatusMisdirectedRequest, "bad_host", "This Host name is not allowed. Use localhost or 127.0.0.1.")
			return
		}
		open := r.URL.Path == "/health" || r.URL.Path == "/ready"
		if s.useAuth && !open {
			tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			sum := sha256.Sum256([]byte(tok))
			if !ok || subtle.ConstantTimeCompare(sum[:], s.token[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeError(w, http.StatusUnauthorized, "unauthorized", "A valid bearer token is required.")
				return
			}
		}
		if r.Method == http.MethodPost {
			if r.URL.Path == "/transcriptions" {
				if mt, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); !strings.EqualFold(strings.TrimSpace(mt), "multipart/form-data") {
					writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Send Content-Type: multipart/form-data with one file part named file.")
					return
				}
			} else if !jsonContentType(r.Header.Get("Content-Type")) {
				writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Send Content-Type: application/json.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func jsonContentType(v string) bool {
	mt, _, _ := strings.Cut(v, ";")
	return strings.EqualFold(strings.TrimSpace(mt), "application/json")
}

// hostName strips the port and brackets from a Host header value.
func hostName(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.Trim(h, "[]"))
}

func hostSet(extra string) map[string]bool {
	m := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	for _, h := range strings.Split(extra, ",") {
		if h = strings.TrimSpace(h); h != "" {
			m[strings.ToLower(h)] = true
		}
	}
	return m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// readBody decodes one JSON object strictly: at most 64 KiB, no unknown
// fields, nothing after the object. An empty body leaves v unchanged if
// emptyOK is set. It writes the error response itself.
func readBody(w http.ResponseWriter, r *http.Request, v any, emptyOK bool) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, e := dec.Token(); !errors.Is(e, io.EOF) {
			err = errors.New("unexpected data after the JSON object")
		}
	}
	var tooBig *http.MaxBytesError
	switch {
	case err == nil, errors.Is(err, io.EOF) && emptyOK:
		return true
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "The request body is larger than 64 KiB.")
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "The body must be one JSON object with only the documented fields.")
	}
	return false
}

// validID writes a 404 for an id that is not a uuid.
func validID(w http.ResponseWriter, id, what string) bool {
	if !uuidRe.MatchString(id) {
		writeError(w, http.StatusNotFound, "not_found", "There is no such "+what+".")
		return false
	}
	return true
}

// fail maps a store or agent error to a response. Unexpected errors are 500s
// logged at WARN without their text, which may hold user data.
func (s *server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "There is no such thread or draft.")
	case errors.Is(err, store.ErrActiveRunExists), errors.Is(err, agent.ErrRunBusy):
		writeError(w, http.StatusConflict, "thread_busy", "The assistant is still working on this thread. Wait for it to finish.")
	case errors.Is(err, agent.ErrUnconfirmed):
		s.mgr.Kick()
		writeError(w, http.StatusConflict, "change_unconfirmed", "Your last approved change is not written to the calendar yet. Try again in a minute.")
	case errors.Is(err, store.ErrHashMismatch):
		writeError(w, http.StatusConflict, "hash_mismatch", "The hash does not match this draft.")
	case errors.Is(err, agent.ErrDraftSuperseded):
		writeError(w, http.StatusConflict, "draft_superseded", "A newer message replaced this draft. Read the thread for the current draft.")
	case errors.Is(err, agent.ErrAlreadyHandled), errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "draft_decided", "This draft was already approved or rejected.")
	default:
		s.log.Warn("request failed", "error_kind", "internal")
		writeError(w, http.StatusInternalServerError, "internal", "Something went wrong. Try again.")
	}
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "The database is not reachable.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ready"}`))
}

func (s *server) createThread(w http.ResponseWriter, r *http.Request) {
	var v struct{}
	if !readBody(w, r, &v, true) {
		return
	}
	id, err := s.store.CreateThread(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id, "timezone": s.zone, "model": s.modelName})
}

func (s *server) getThread(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(w, id, "thread") {
		return
	}
	if err := s.store.Thread(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	// Read the state first: an idle state then implies its steps are visible.
	state, err := s.agent.ThreadState(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	steps, err := s.store.ThreadSteps(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	msgs := []agent.StepView{}
	for _, st := range steps {
		if v, ok := agent.ViewStep(st); ok {
			msgs = append(msgs, v)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "timezone": s.zone, "model": s.modelName, "messages": msgs, "state": state})
}

func (s *server) postMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(w, id, "thread") {
		return
	}
	var v struct {
		Text string `json:"text"`
	}
	if !readBody(w, r, &v, false) {
		return
	}
	switch n := utf8.RuneCountInString(v.Text); {
	case strings.TrimSpace(v.Text) == "":
		writeError(w, http.StatusBadRequest, "bad_request", "text must not be empty.")
		return
	case n > maxMessage:
		writeError(w, http.StatusBadRequest, "message_too_long", "text must be at most 4000 characters.")
		return
	}
	if !s.hasModel {
		writeError(w, http.StatusServiceUnavailable, "no_model", "No model is configured. Set ANTHROPIC_API_KEY, or SCHEDULER_FAKES=1 for the demo model.")
		return
	}
	release, ok := s.mgr.Reserve()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "busy", "Too many runs at once. Try again soon.")
		return
	}
	// The run must outlive the request, so it uses its own context.
	started, err := s.agent.StartRun(context.WithoutCancel(r.Context()), id, v.Text)
	if err != nil {
		release()
		s.fail(w, err)
		return
	}
	s.mgr.Go(release, started)
	writeJSON(w, http.StatusAccepted, map[string]string{"run_id": started.RunID})
}

func (s *server) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	id := r.PathValue("id")
	if !validID(w, id, "draft") {
		return
	}
	var d agent.Decision
	d.Approve = approve
	if approve {
		var v struct {
			Hash string `json:"hash"`
		}
		if !readBody(w, r, &v, false) {
			return
		}
		if v.Hash == "" {
			writeError(w, http.StatusBadRequest, "bad_request", "hash is required.")
			return
		}
		d.Hash = v.Hash
	} else {
		var v struct {
			Reason string `json:"reason"`
		}
		if !readBody(w, r, &v, true) {
			return
		}
		d.Reason = v.Reason
	}
	release, ok := s.mgr.Reserve()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "busy", "Too many runs at once. Try again soon.")
		return
	}
	started, err := s.agent.Decide(context.WithoutCancel(r.Context()), id, d)
	if err != nil {
		release()
		s.fail(w, err)
		return
	}
	s.mgr.Go(release, started)
	writeJSON(w, http.StatusAccepted, map[string]string{"run_id": started.RunID})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the Flusher and the deadlines.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// logRequests logs one INFO line per request: method, route pattern, status
// and duration. It logs no path, header or body.
func logRequests(log *slog.Logger, clk clock.Clock, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := clk.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Info("request", "method", r.Method, "route", r.Pattern, "status", rec.status,
			"duration_ms", clk.Now().Sub(start).Milliseconds())
	})
}
