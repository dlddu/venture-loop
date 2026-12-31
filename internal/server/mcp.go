package server

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/instructions"
	"github.com/dlddu/venture-loop/internal/questions"
	"github.com/dlddu/venture-loop/internal/runs"
)

const latestProtocol = "2025-06-18"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var tools = []map[string]any{
	{
		"name":        "request_action",
		"description": "Ask the gateway to do one action. Every request is decided by policy and recorded in the ledger. Verdicts: allow, deny, approval (a person decides).",
		"inputSchema": map[string]any{
			"type":     "object",
			"required": []string{"action", "reason"},
			"properties": map[string]any{
				"action":     map[string]any{"type": "string", "description": "An action name from gateway_status."},
				"experiment": map[string]any{"type": "string", "description": "The experiment this is for, if any."},
				"amount":     map[string]any{"type": "integer", "minimum": 0, "description": "Money involved, in the policy's currency."},
				"reason":     map[string]any{"type": "string", "description": "Why the agent wants this. Recorded."},
				"params":     map[string]any{"type": "object", "description": "Action-specific parameters."},
			},
		},
	},
	{
		"name":        "history",
		"description": "What happened before this run: the last agent runs with their final reports, the last gateway requests (who asked what, the verdict, and whether it worked), the questions to the owner with their answers, and the owner's instructions (instructions: the ones still open; instructions_closed: the last finished ones). Read it first so you continue the work instead of repeating it, follow any answer, and carry out open instructions before anything else.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"runs":     map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "description": "Runs to show (default 5)."},
			"requests": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "Requests to show (default 30)."},
		}},
	},
	{
		"name":        "ask_owner",
		"description": "Ask the owner a decision only a person may make (see CLAUDE.md: when to ask). The owner gets a push and answers on the console; the answer shows in history. Give 2-4 options with cost, risk and whether each can be undone, your recommendation and why, a deadline and the default taken if nobody answers (the safe one). At most 3 open questions.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"title", "context", "options", "recommend", "why", "default"}, "properties": map[string]any{
			"title":   map[string]any{"type": "string", "description": "One line: what is being decided."},
			"context": map[string]any{"type": "string", "description": "Why it needs a person, and what you found."},
			"options": map[string]any{"type": "array", "minItems": 2, "maxItems": 4, "items": map[string]any{"type": "object", "required": []string{"label", "detail"},
				"properties": map[string]any{"label": map[string]any{"type": "string"}, "detail": map[string]any{"type": "string", "description": "Cost, risk, can it be undone."}}}},
			"recommend":      map[string]any{"type": "integer", "minimum": 1, "description": "Number (1-based) of the option you recommend."},
			"why":            map[string]any{"type": "string", "description": "Why you recommend it."},
			"default":        map[string]any{"type": "integer", "minimum": 1, "description": "Number (1-based) of the option taken if nobody answers by the deadline."},
			"deadline_hours": map[string]any{"type": "integer", "minimum": 4, "maximum": 168, "description": "Default 48."},
			"experiment":     map[string]any{"type": "string"},
		}},
	},
	{
		"name":        "report_instruction",
		"description": "Report on an open instruction from the owner (history: instructions). progress: started, the next run continues. done: carried out and checked. blocked: cannot be carried out, the note says why and what would unblock it. done and blocked close it. The owner reads the note on the console.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"id", "state", "note"}, "properties": map[string]any{
			"id":    map[string]any{"type": "integer", "minimum": 1, "description": "The instruction's id."},
			"state": map[string]any{"type": "string", "enum": []string{instructions.StateProgress, instructions.StateDone, instructions.StateBlocked}},
			"note":  map[string]any{"type": "string", "description": "What you did, how you checked it, and what is left. At most 1000 characters."},
		}},
	},
	{
		"name":        "settlement",
		"description": "Money per experiment from the ledger: orders, revenue, fees, refunds and net profit, for the last N days (KST), in each currency's minor unit (cents).",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"days": map[string]any{"type": "integer", "minimum": 1, "maximum": 90, "description": "Days back from now (default 30)."},
		}},
	},
	{
		"name":        "gateway_status",
		"description": "The write switch and the action list with each action's kind, verdict and limit.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	agent, ok := s.agent(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		writeJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error: want one JSON-RPC 2.0 request"}})
		return
	}
	if len(req.ID) == 0 {
		// A notification (initialized, cancelled): nothing to answer.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rerr := s.dispatch(agent, req)
	writeJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rerr})
}

func (s *Server) dispatch(agent string, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := p.ProtocolVersion
		if version == "" {
			version = latestProtocol
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "venture-loop", "version": s.cfg.Version},
			"instructions":    "Every change you want goes through request_action. Read history and gateway_status first.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, "invalid params"}
		}
		return s.callTool(agent, p.Name, p.Arguments)
	default:
		return nil, &rpcError{-32601, "method not found: " + req.Method}
	}
}

func toolResult(v any, isError bool) map[string]any {
	text, _ := json.Marshal(v)
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(text)}},
		"structuredContent": v,
		"isError":           isError,
	}
}

func (s *Server) callTool(agent, name string, args json.RawMessage) (any, *rpcError) {
	switch name {
	case "gateway_status":
		return toolResult(s.gw.Status(), false), nil
	case "history":
		var a struct{ Runs, Requests int }
		json.Unmarshal(args, &a)
		a.Runs, a.Requests = within(a.Runs, 5, 20), within(a.Requests, 30, 100)
		out := map[string]any{"requests": s.gw.RecentRequests(a.Requests), "runs": []runs.Run{}}
		if s.cfg.Runs != nil {
			out["runs"] = s.cfg.Runs.Recent(a.Runs)
		}
		if s.cfg.Questions != nil {
			out["questions"] = s.cfg.Questions.Recent(10)
		}
		if s.cfg.Instructions != nil {
			out["instructions"], out["instructions_closed"] = s.cfg.Instructions.Split(5)
		}
		return toolResult(out, false), nil
	case "ask_owner":
		if s.cfg.Questions == nil {
			return toolResult(map[string]string{"error": "questions are off"}, true), nil
		}
		var a questions.Ask
		if err := json.Unmarshal(args, &a); err != nil {
			return toolResult(map[string]string{"error": "invalid arguments: " + err.Error()}, true), nil
		}
		q, err := s.cfg.Questions.AskOwner(agent, a)
		if err != nil {
			return toolResult(map[string]string{"error": err.Error()}, true), nil
		}
		return toolResult(map[string]any{"question": q.ID, "deadline": q.Deadline, "default": q.Default,
			"note": "The owner is notified (at 08:00 KST if asked at night). Leave this matter until history shows the answer; at the deadline the default is taken."}, false), nil
	case "report_instruction":
		if s.cfg.Instructions == nil {
			return toolResult(map[string]string{"error": "instructions are off"}, true), nil
		}
		var a struct {
			ID    int64  `json:"id"`
			State string `json:"state"`
			Note  string `json:"note"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return toolResult(map[string]string{"error": "invalid arguments: " + err.Error()}, true), nil
		}
		i, err := s.cfg.Instructions.Report(agent, a.ID, a.State, a.Note)
		if err != nil {
			return toolResult(map[string]string{"error": err.Error()}, true), nil
		}
		return toolResult(map[string]any{"instruction": i.ID, "state": i.State, "open": i.Open()}, false), nil
	case "settlement":
		var a struct{ Days int }
		json.Unmarshal(args, &a)
		days := within(a.Days, 30, 90)
		to := now()
		return toolResult(s.gw.Settle(to.AddDate(0, 0, -days), to), false), nil
	case "request_action":
		var req gateway.Request
		if len(args) > 0 {
			if err := json.Unmarshal(args, &req); err != nil {
				return toolResult(map[string]string{"error": "invalid arguments: " + err.Error()}, true), nil
			}
		}
		if req.Action == "" || req.Reason == "" {
			return toolResult(map[string]string{"error": "action and reason are required"}, true), nil
		}
		req.Agent = agent // recorded from the token, never from the arguments
		d, err := s.gw.Handle(req)
		if err != nil {
			slog.Error("handle", "error", err)
			return toolResult(map[string]string{"error": "not recorded, refused"}, true), nil
		}
		return toolResult(d, false), nil
	default:
		return nil, &rpcError{-32602, "unknown tool: " + name}
	}
}

// within returns v, or def when v is not set, capped at max.
func within(v, def, max int) int {
	if v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}
