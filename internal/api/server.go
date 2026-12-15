// Package api exposes the orchestrator over HTTP (JSON + SSE).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// Workers is the subset of *worker.Manager the API needs.
type Workers interface {
	Cancel(ctx context.Context, id, actor string) (*task.Task, error)
	CleanupWorktree(ctx context.Context, id string) (*task.Task, error)
	HasRuntime(name string) bool
	RuntimeNames() []string
	Running() int
	MaxWorkers() int
	SetMaxWorkers(n int)
	Decide(ctx context.Context, id string, approve bool, reviewedSHA, comment, actor string) (*task.Task, error)
}

// Defaults are applied to new tasks when the request omits them.
type Defaults struct {
	Runtime       string
	Timeout       time.Duration
	BudgetUSD     float64
	MaxIterations int
	Research      bool
}

// Options configures the server.
type Options struct {
	Store          *store.Store
	Bus            *events.Bus
	Workers        Workers
	Wake           func() // nudges the scheduler
	Token          string
	CookieSecure   bool
	AllowedOrigins []string
	// TailscaleUsers may authenticate via `tailscale serve` identity headers.
	TailscaleUsers []string
	// MaxWorkersLimit bounds PUT /api/system/workers.
	MaxWorkersLimit int
	AllowedRoots    []string
	Defaults        Defaults
	Version         string
	Logger          *slog.Logger
}

// Server implements http.Handler.
type Server struct {
	workersMu sync.Mutex // serializes setWorkers
	opts      Options
	store     *store.Store
	auth      *auth
	log       *slog.Logger
	mux       *http.ServeMux
}

// New builds the HTTP handler.
func New(o Options) *Server {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Wake == nil {
		o.Wake = func() {}
	}
	s := &Server{opts: o, store: o.Store, auth: newAuth(o.Token, o.CookieSecure, o.AllowedOrigins, o.TailscaleUsers), log: o.Logger, mux: http.NewServeMux()}

	s.mux.HandleFunc("GET /api/healthz", s.healthz)
	s.mux.HandleFunc("POST /api/session", s.login)
	s.mux.HandleFunc("DELETE /api/session", s.logout)

	protected := map[string]http.HandlerFunc{
		"GET /api/session":               s.sessionInfo,
		"GET /api/system":                s.system,
		"PUT /api/system/workers":        s.setWorkers,
		"GET /api/repositories":          s.listRepos,
		"POST /api/repositories":         s.createRepo,
		"GET /api/repositories/{id}":     s.getRepo,
		"PATCH /api/repositories/{id}":   s.updateRepo,
		"DELETE /api/repositories/{id}":  s.deleteRepo,
		"GET /api/schedules":             s.listSchedules,
		"POST /api/schedules":            s.createSchedule,
		"GET /api/schedules/{id}":        s.getSchedule,
		"PATCH /api/schedules/{id}":      s.updateSchedule,
		"DELETE /api/schedules/{id}":     s.deleteSchedule,
		"GET /api/tasks":                 s.listTasks,
		"POST /api/tasks":                s.createTask,
		"GET /api/tasks/{id}":            s.getTask,
		"POST /api/tasks/{id}/cancel":    s.cancelTask,
		"POST /api/tasks/{id}/retry":     s.retryTask,
		"POST /api/tasks/{id}/cleanup":   s.cleanupTask,
		"POST /api/tasks/{id}/approve":   s.approveTask,
		"POST /api/tasks/{id}/reject":    s.rejectTask,
		"GET /api/tasks/{id}/approvals":  s.listApprovals,
		"GET /api/tasks/{id}/diff":       s.taskDiff,
		"GET /api/tasks/{id}/executions": s.listExecutions,
		"GET /api/executions":            s.listAllExecutions,
		"GET /api/tasks/{id}/events":     s.listEvents,
		"GET /api/tasks/{id}/logs":       s.listLogs,
		"GET /api/tasks/{id}/stream":     s.taskStream,
		"GET /api/stream":                s.globalStream,
	}
	for pattern, h := range protected {
		s.mux.Handle(pattern, s.requireAuth(h))
	}
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	// Every route lives under /api. A reverse proxy mounted at /api (tailscale
	// serve --set-path=/api) may or may not strip that prefix; accept both.
	if p := r.URL.Path; p != "/api" && !strings.HasPrefix(p, "/api/") {
		r.URL.Path = "/api" + p
		r.URL.RawPath = ""
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !s.auth.originOK(r) {
		writeError(w, http.StatusForbidden, "forbidden", "origin not allowed")
		return
	}
	if !s.auth.checkToken(req.Token) {
		s.auth.penalize() // slow down guessing
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid token")
		return
	}
	http.SetCookie(w, s.auth.newSession())
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, s.auth.clearSession())
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) sessionInfo(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"authenticated": true, "method": "token"}
	if s.auth.identify(r) == authTailscale {
		out["method"], out["user"] = "tailscale", s.auth.tailscaleUser(r)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) system(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":         s.opts.Version,
		"runtimes":        s.opts.Workers.RuntimeNames(),
		"default_runtime": s.opts.Defaults.Runtime,
		"workers":         map[string]int{"running": s.opts.Workers.Running(), "max": s.opts.Workers.MaxWorkers(), "limit": max(s.opts.MaxWorkersLimit, 1)},
		"defaults": map[string]any{
			"timeout_sec":    int(s.opts.Defaults.Timeout.Seconds()),
			"budget_usd":     s.opts.Defaults.BudgetUSD,
			"max_iterations": s.opts.Defaults.MaxIterations,
			"research":       s.opts.Defaults.Research,
		},
	})
}

// setWorkers changes the concurrency limit and stores it so it survives restarts.
func (s *Server) setWorkers(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Max *int `json:"max"`
	}
	if !decode(w, r, &in) {
		return
	}
	limit := max(s.opts.MaxWorkersLimit, 1)
	// Keep the stored value and the running limit in step under concurrent PUTs.
	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	if in.Max == nil || *in.Max < 1 || *in.Max > limit {
		writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("max must be 1-%d", limit))
		return
	}
	if err := s.store.SetSetting(r.Context(), store.SettingMaxWorkers, strconv.Itoa(*in.Max)); err != nil {
		s.storeError(w, err)
		return
	}
	s.opts.Workers.SetMaxWorkers(*in.Max)
	s.log.Info("max workers changed", "max", *in.Max)
	writeJSON(w, http.StatusOK, map[string]int{"running": s.opts.Workers.Running(), "max": s.opts.Workers.MaxWorkers(), "limit": limit})
}

// --- helpers ---

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: msg}})
}

func (s *Server) storeError(w http.ResponseWriter, err error) {
	var inv *task.ErrInvalidTransition
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "not found")
	case errors.As(err, &inv):
		writeError(w, http.StatusConflict, "invalid_transition", inv.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	default:
		s.log.Error("request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}
