// Package server exposes the gateway over HTTP.
//
//	GET  /healthz        liveness and readiness
//	POST /mcp            MCP (JSON-RPC 2.0, streamable HTTP without SSE) for agents
//	GET  /admin/agents   agents that have a token (names only), for people
//	POST /admin/agents   issue (or replace) an agent's token; the token is in this answer only
//	DELETE /admin/agents/{name}  revoke an agent's token
//	GET  /admin/approvals  requests waiting for a person
//	POST /admin/approvals/{id}  a person's answer: {"approve": bool, "by", "reason"}
//	GET  /admin/writes   write switch state, for people
//	POST /admin/writes   turn the write switch on or off, for people
//	GET  /admin/runs     agent runs, newest last
//	POST /admin/runs     start an agent run now: {"by", "reason"} (counts against the day's budget)
//	GET  /admin/settlement  per-experiment money for a KST day (?date=YYYY-MM-DD, default today)
//	POST /webhooks/polar   Polar order webhooks; the only path exposed to the internet
//
// Agents authenticate with a bearer token issued through /admin/agents (the
// ledger keeps only its hash) or, for kind e2e, listed in AGENT_TOKENS. With
// no tokens every MCP call is refused (fail closed) unless MCP_AUTH_DISABLED
// is set. The admin endpoints need ADMIN_TOKEN; without it they are off.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/dlddu/venture-loop/internal/dev"
	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/instructions"
	"github.com/dlddu/venture-loop/internal/questions"
	"github.com/dlddu/venture-loop/internal/runs"
	"github.com/dlddu/venture-loop/internal/smoke"
)

// Config holds the credentials the server checks.
type Config struct {
	// AgentTokens maps a bearer token to the agent name recorded in the ledger.
	AgentTokens map[string]string
	// AuthDisabled lets any caller in as "anonymous". For kind e2e only.
	AuthDisabled bool
	// AdminToken guards /admin/writes. Empty turns the endpoint off.
	AdminToken string
	Version    string
	// PolarWebhookSecret gives the key that verifies POST /webhooks/polar. It
	// is asked on every webhook, so a rotated key applies without a restart.
	// Nil or empty turns the endpoint off (503): an unconfigured receiver
	// never records anything.
	PolarWebhookSecret func() string
	// Runs is the agent runner; nil turns /admin/runs off and leaves run
	// history out of the agents' history tool.
	Runs Runs
	// Dev is the dev runner; nil turns /admin/dev off.
	Dev interface{ Runs() []dev.Run }
	// Smoke is the post-deploy watcher; nil turns /admin/smoke off.
	Smoke Smoke
	// Questions is the owner question desk; nil turns ask_owner off.
	Questions *questions.Desk
	// Instructions are the owner's instructions to the agents; nil turns
	// report_instruction off.
	Instructions *instructions.Desk
}

// Smoke is what the server needs from the post-deploy watcher.
type Smoke interface {
	Track(pr int, experiment, by, reason string) error
	Results() []smoke.Result
}

// Runs is what the server needs from the agent runner.
type Runs interface {
	StartNow(ctx context.Context, by string) (runs.Run, error)
	Runs() []runs.Run
	Recent(n int) []runs.Run
}

// ParseAgentTokens reads "name=token,name2=token2".
func ParseAgentTokens(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, token, ok := strings.Cut(pair, "=")
		if !ok || name == "" || len(token) < 16 {
			return nil, errors.New("AGENT_TOKENS: want name=token pairs, tokens of 16+ characters")
		}
		out[token] = name
	}
	return out, nil
}

// Server serves the gateway.
type Server struct {
	gw  *gateway.Gateway
	cfg Config
}

// New builds the HTTP handler.
func New(gw *gateway.Gateway, cfg Config) http.Handler {
	s := &Server{gw: gw, cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /mcp", s.handleMCP)
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "POST")
		http.Error(w, "this server does not open SSE streams", http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("POST /webhooks/polar", s.polarWebhook)
	mux.HandleFunc("GET /admin/settlement", s.adminOnly(s.getSettlement))
	mux.HandleFunc("GET /admin/agents", s.adminOnly(s.getAgents))
	mux.HandleFunc("POST /admin/agents", s.adminOnly(s.postAgent))
	mux.HandleFunc("DELETE /admin/agents/{name}", s.adminOnly(s.deleteAgent))
	mux.HandleFunc("GET /admin/approvals", s.adminOnly(s.getApprovals))
	mux.HandleFunc("POST /admin/approvals/{id}", s.adminOnly(s.postApproval))
	mux.HandleFunc("GET /admin/writes", s.adminOnly(s.getWrites))
	mux.HandleFunc("POST /admin/writes", s.adminOnly(s.postWrites))
	mux.HandleFunc("GET /admin/runs", s.adminOnly(s.getRuns))
	mux.HandleFunc("POST /admin/runs", s.adminOnly(s.postRun))
	mux.HandleFunc("GET /admin/smoke", s.adminOnly(s.getSmoke))
	mux.HandleFunc("POST /admin/smoke", s.adminOnly(s.postSmoke))
	mux.HandleFunc("GET /admin/dev", s.adminOnly(func(w http.ResponseWriter, _ *http.Request) {
		if s.cfg.Dev == nil {
			http.Error(w, "dev runs are off", http.StatusServiceUnavailable)
			return
		}
		out := s.cfg.Dev.Runs()
		if out == nil {
			out = []dev.Run{}
		}
		writeJSON(w, http.StatusOK, out)
	}))
	return mux
}

func bearer(r *http.Request) string {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func (s *Server) agent(r *http.Request) (string, bool) {
	if s.cfg.AuthDisabled {
		return "anonymous", true
	}
	tok := bearer(r)
	if tok == "" {
		return "", false
	}
	for known, name := range s.cfg.AgentTokens {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(known)) == 1 {
			return name, true
		}
	}
	return s.gw.AgentFor(tok)
}

func (s *Server) adminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AdminToken == "" {
			http.Error(w, "admin endpoint is off: ADMIN_TOKEN is not set", http.StatusNotFound)
			return
		}
		if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.cfg.AdminToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) getWrites(w http.ResponseWriter, _ *http.Request) {
	st := s.gw.Status()
	writeJSON(w, http.StatusOK, map[string]bool{"writes_enabled": st.WritesEnabled, "forced_disabled": st.ForcedDisabled})
}

func (s *Server) postWrites(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool  `json:"enabled"`
		By      string `json:"by"`
		Reason  string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || body.Enabled == nil || body.Reason == "" {
		http.Error(w, `want {"enabled": bool, "by": "...", "reason": "..."}`, http.StatusBadRequest)
		return
	}
	by := body.By
	if by == "" {
		by = "admin"
	}
	if err := s.gw.SetWrites(*body.Enabled, by, body.Reason); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, gateway.ErrForcedDisabled) {
			code = http.StatusConflict
		}
		slog.Error("set writes", "error", err)
		http.Error(w, err.Error(), code)
		return
	}
	s.getWrites(w, r)
}

func (s *Server) getAgents(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.gw.Agents())
}

func (s *Server) postAgent(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name, By, Reason string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || body.Name == "" || body.By == "" || body.Reason == "" {
		http.Error(w, `want {"name": "...", "by": "...", "reason": "..."}`, http.StatusBadRequest)
		return
	}
	token, err := s.gw.IssueAgent(body.Name, body.By, body.Reason)
	if errors.Is(err, gateway.ErrBadAgentName) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		slog.Error("issue agent", "error", err)
		http.Error(w, "not issued", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]string{"name": body.Name, "token": token})
}

func (s *Server) deleteAgent(w http.ResponseWriter, r *http.Request) {
	by, reason := r.URL.Query().Get("by"), r.URL.Query().Get("reason")
	if by == "" || reason == "" {
		http.Error(w, "want ?by=...&reason=...", http.StatusBadRequest)
		return
	}
	err := s.gw.RevokeAgent(r.PathValue("name"), by, reason)
	if errors.Is(err, gateway.ErrUnknownAgent) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Error("revoke agent", "error", err)
		http.Error(w, "not revoked", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getApprovals(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.gw.Pending())
}

func (s *Server) postApproval(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Approve *bool  `json:"approve"`
		By      string `json:"by"`
		Reason  string `json:"reason"`
	}
	if err != nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body) != nil || body.Approve == nil || body.By == "" {
		http.Error(w, `want /admin/approvals/<id> with {"approve": bool, "by": "...", "reason": "..."}`, http.StatusBadRequest)
		return
	}
	d, err := s.gw.DecideApproval(id, *body.Approve, body.By, body.Reason)
	if errors.Is(err, gateway.ErrNotPending) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Error("decide approval", "error", err)
		http.Error(w, "not decided", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) getRuns(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.Runs == nil {
		http.Error(w, "agent runs are off", http.StatusServiceUnavailable)
		return
	}
	all := s.cfg.Runs.Runs()
	if len(all) > 50 {
		all = all[len(all)-50:]
	}
	writeJSON(w, http.StatusOK, all)
}

func (s *Server) postRun(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Runs == nil {
		http.Error(w, "agent runs are off", http.StatusServiceUnavailable)
		return
	}
	var body struct{ By, Reason string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || body.By == "" || body.Reason == "" {
		http.Error(w, `want {"by": "...", "reason": "..."}`, http.StatusBadRequest)
		return
	}
	run, err := s.cfg.Runs.StartNow(r.Context(), body.By+": "+body.Reason)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *Server) getSmoke(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.Smoke == nil {
		http.Error(w, "smoke watcher is off", http.StatusServiceUnavailable)
		return
	}
	out := s.cfg.Smoke.Results()
	if out == nil {
		out = []smoke.Result{}
	}
	writeJSON(w, http.StatusOK, out)
}

// postSmoke asks the watcher to follow a PR it did not open (a person's
// change, or a rehearsal of the revert).
func (s *Server) postSmoke(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Smoke == nil {
		http.Error(w, "smoke watcher is off", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		PR         int    `json:"pr"`
		Experiment string `json:"experiment"`
		By         string `json:"by"`
		Reason     string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, `want {"pr": 1, "experiment": "...", "by": "...", "reason": "..."}`, http.StatusBadRequest)
		return
	}
	if err := s.cfg.Smoke.Track(body.PR, body.Experiment, body.By, body.Reason); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"tracking": body.PR, "experiment": body.Experiment})
}
