package web

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"stay-alive/internal/config"
	"stay-alive/internal/scheduler"
	"stay-alive/internal/store"
)

//go:embed static/*
var staticFiles embed.FS

type Options struct {
	AuthUser string
	AuthPass string
	Version  string
	// Storage is a human-readable description of where targets are stored.
	Storage string
}

type Server struct {
	cfg       *config.Manager
	sched     *scheduler.Scheduler
	history   *store.HistoryStore
	opts      Options
	startedAt time.Time
	handler   http.Handler
}

type TargetView struct {
	config.PublicTarget
	NextRun *time.Time        `json:"nextRun,omitempty"`
	Stats   store.TargetStats `json:"stats"`
}

type OverviewResponse struct {
	Version    string       `json:"version"`
	ServerTime time.Time    `json:"serverTime"`
	Timezone   string       `json:"timezone"`
	StartedAt  time.Time    `json:"startedAt"`
	Storage    string       `json:"storage"`
	Summary    SummaryStats `json:"summary"`
	Targets    []TargetView `json:"targets"`
}

type SummaryStats struct {
	Total   int `json:"total"`
	Enabled int `json:"enabled"`
	Healthy int `json:"healthy"`
	Failing int `json:"failing"`
	Pending int `json:"pending"`
	Paused  int `json:"paused"`
}

func NewServer(cfg *config.Manager, sched *scheduler.Scheduler, history *store.HistoryStore, opts Options) *Server {
	if opts.Version == "" {
		opts.Version = "2.0.0"
	}
	if opts.AuthUser == "" {
		opts.AuthUser = "admin"
	}

	s := &Server{
		cfg:       cfg,
		sched:     sched,
		history:   history,
		opts:      opts,
		startedAt: time.Now().UTC(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/overview", s.withAuth(s.handleOverview))
	mux.HandleFunc("POST /api/targets", s.withAuth(s.handleCreateTarget))
	mux.HandleFunc("PUT /api/targets/{id}", s.withAuth(s.handleUpdateTarget))
	mux.HandleFunc("DELETE /api/targets/{id}", s.withAuth(s.handleDeleteTarget))
	mux.HandleFunc("POST /api/targets/{id}/toggle", s.withAuth(s.handleToggleTarget))
	mux.HandleFunc("POST /api/targets/{id}/ping", s.withAuth(s.handlePingTarget))
	mux.HandleFunc("POST /api/ping-all", s.withAuth(s.handlePingAll))
	mux.HandleFunc("GET /api/history", s.withAuth(s.handleHistory))
	mux.HandleFunc("POST /api/test-connection", s.withAuth(s.handleTestConnection))

	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic("embed static fs: " + err.Error())
	}
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/", s.withAuthHandler(fileServer))

	// Reject cross-site state-changing requests (CSRF). Browsers re-send Basic
	// Auth credentials automatically, so this matters once the UI is public.
	s.handler = http.NewCrossOriginProtection().Handler(securityHeaders(mux))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkAuth(w, r) {
			return
		}
		next(w, r)
	}
}

func (s *Server) withAuthHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.checkAuth(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.opts.AuthPass == "" {
		// Without a password, only serve requests that both come from this
		// machine and are addressed to a loopback host name. The peer check
		// stops remote clients (who can send any Host header they like); the
		// Host check stops DNS rebinding, where a web page points its own
		// domain at 127.0.0.1, and requests relayed by a local reverse proxy
		// for a public domain.
		if !isLoopbackPeer(r.RemoteAddr) || !isLoopbackHost(r.Host) {
			http.Error(w, "Forbidden: set STAY_ALIVE_PASSWORD to serve non-local clients", http.StatusForbidden)
			return false
		}
		return true
	}
	user, pass, ok := r.BasicAuth()
	if !ok ||
		subtle.ConstantTimeCompare([]byte(user), []byte(s.opts.AuthUser)) != 1 ||
		subtle.ConstantTimeCompare([]byte(pass), []byte(s.opts.AuthPass)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="stay-alive"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"version":   s.opts.Version,
		"uptimeSec": int64(time.Since(s.startedAt).Seconds()),
		"active":    s.sched.ActiveCount(),
	})
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	targets := s.cfg.List()
	views := make([]TargetView, 0, len(targets))
	summary := SummaryStats{
		Total: len(targets),
	}

	for _, t := range targets {
		stats := s.history.Stats(t.ID)
		view := TargetView{
			PublicTarget: t.ToPublic(),
			NextRun:      s.sched.NextRun(t.ID),
			Stats:        stats,
		}
		views = append(views, view)

		if !t.Enabled {
			summary.Paused++
			continue
		}
		summary.Enabled++
		if stats.LastResult == nil {
			summary.Pending++
		} else if stats.LastResult.Success {
			summary.Healthy++
		} else {
			summary.Failing++
		}
	}

	tzName, offset := time.Now().Zone()
	tzDisplay := tzName
	if offset != 0 {
		sign := "+"
		if offset < 0 {
			sign = "-"
			offset = -offset
		}
		tzDisplay = tzName + " (UTC" + sign + strconv.Itoa(offset/3600) + ")"
	}

	writeJSON(w, http.StatusOK, OverviewResponse{
		Version:    s.opts.Version,
		ServerTime: time.Now(),
		Timezone:   tzDisplay,
		StartedAt:  s.startedAt,
		Storage:    s.opts.Storage,
		Summary:    summary,
		Targets:    views,
	})
}

func (s *Server) handleCreateTarget(w http.ResponseWriter, r *http.Request) {
	var req config.Target
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	created, err := s.cfg.Add(r.Context(), req)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}

	if err := s.sched.SyncTarget(created); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, TargetView{
		PublicTarget: created.ToPublic(),
		NextRun:      s.sched.NextRun(created.ID),
		Stats:        s.history.Stats(created.ID),
	})
}

func (s *Server) handleUpdateTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req config.Target
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	updated, err := s.cfg.Update(r.Context(), id, req)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}

	if err := s.sched.SyncTarget(updated); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, TargetView{
		PublicTarget: updated.ToPublic(),
		NextRun:      s.sched.NextRun(updated.ID),
		Stats:        s.history.Stats(updated.ID),
	})
}

func (s *Server) handleDeleteTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.cfg.Delete(r.Context(), id); err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	s.sched.RemoveTarget(id)
	s.history.DeleteTarget(id)
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleToggleTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	updated, err := s.cfg.Toggle(r.Context(), id)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}

	if err := s.sched.SyncTarget(updated); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, TargetView{
		PublicTarget: updated.ToPublic(),
		NextRun:      s.sched.NextRun(updated.ID),
		Stats:        s.history.Stats(updated.ID),
	})
}

func (s *Server) handlePingTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	res, err := s.sched.PingNow(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePingAll(w http.ResponseWriter, r *http.Request) {
	results := s.sched.PingAll(r.Context(), "manual")
	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"count":   len(results),
	})
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	targetID := r.URL.Query().Get("targetId")
	limit := 50
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	entries := s.history.List(targetID, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": entries,
	})
}

func (s *Server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	var req config.Target
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Same clean-up as saving, so the test checks what Save would store.
	config.Normalize(&req)

	// If editing an existing target, hydrate masked/blank secrets from storage.
	if req.ID != "" {
		if existing, ok := s.cfg.Get(req.ID); ok {
			if err := config.HydrateSecrets(&req, existing); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	}

	if req.Name == "" {
		req.Name = "Connection Test"
	}
	if req.Schedule == "" {
		req.Schedule = "0 0 * * *"
	}

	if err := config.ValidateTarget(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res := s.sched.TestTarget(r.Context(), req)
	writeJSON(w, http.StatusOK, res)
}

// statusFor maps manager errors to HTTP status codes: unknown IDs are 404,
// storage failures 500, everything else is a validation error (400).
func statusFor(err error) int {
	switch {
	case errors.Is(err, config.ErrNotFound):
		return http.StatusNotFound
	case strings.HasPrefix(err.Error(), "save target:"), strings.HasPrefix(err.Error(), "delete target:"):
		return http.StatusInternalServerError
	default:
		return http.StatusBadRequest
	}
}

// isLoopbackPeer reports whether a connection's remote address is loopback.
func isLoopbackPeer(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; frame-ancestors 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON payload: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
