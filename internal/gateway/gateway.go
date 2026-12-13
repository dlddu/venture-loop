// Package gateway is the single place where AI agents ask to change anything.
//
// An allowed request runs its Executor, if one is registered for the action,
// and the result is recorded as a second ledger line. Without an executor an
// allowed request is recorded and answered "no_executor".
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/settle"
	"github.com/dlddu/venture-loop/policy"
)

// Ledger entry types.
const (
	EntryActionRequest = "action_request"
	EntryActionResult  = "action_result"
	EntryWritesSwitch  = "writes_switch"
)

// ReasonInvalidParams refuses a request whose params its executor cannot use.
const ReasonInvalidParams = "invalid_params"

// Executor carries out one kind of action once the gateway allows it.
type Executor interface {
	// Amount reads the money the request moves from its params. It replaces
	// whatever amount the agent sent, so the limit is checked against what
	// will actually happen. An error refuses the request (invalid_params).
	Amount(req Request) (int64, error)
	// Execute does the action. id is the ledger line of the request.
	Execute(ctx context.Context, id int64, req Request) (json.RawMessage, error)
}

// PersonOnly is implemented by executors whose approval must come from a
// person looking at the request (experiment.delete): it goes to venture-loop's
// own approval page, never to an approver that may answer by itself.
type PersonOnly interface {
	PersonOnly() bool
}

func personOnly(ex Executor) bool {
	po, ok := ex.(PersonOnly)
	return ok && po.PersonOnly()
}

// ActionResult is the ledger line written after an executor ran.
type ActionResult struct {
	RequestID  int64           `json:"request_id"`
	Action     string          `json:"action"`
	Experiment string          `json:"experiment,omitempty"`
	OK         bool            `json:"ok"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// Request is what an agent asks for.
type Request struct {
	Agent      string          `json:"agent"`
	Action     string          `json:"action"`
	Experiment string          `json:"experiment,omitempty"`
	Amount     int64           `json:"amount,omitempty"`
	Reason     string          `json:"reason"`
	Params     json.RawMessage `json:"params,omitempty"`
}

// Decision is what the gateway answers.
type Decision struct {
	ID      int64   `json:"id"`
	Action  string  `json:"action"`
	Verdict Verdict `json:"verdict"`
	Reason  string  `json:"reason"`
	Outcome string  `json:"outcome"`
	Detail  string  `json:"detail,omitempty"`
	// Result is the executor's answer when Outcome is done.
	Result json.RawMessage `json:"result,omitempty"`
}

// Outcomes recorded with a decision.
const (
	OutcomeRefused       = "refused"
	OutcomeNoExecutor    = "no_executor"
	OutcomeAwaitingHuman = "awaiting_human"
	OutcomeExecuting     = "executing"
	OutcomeDone          = "done"
	OutcomeFailed        = "failed"
)

// ExecuteTimeout bounds one executor run.
var ExecuteTimeout = 30 * time.Second

// Notifier tells a person what needs them: a decision waiting, or the write
// switch moving. Implementations must not block (internal/notify sends in the
// background).
type Notifier interface {
	ApprovalRequested(d Decision, req Request)
	WritesChanged(enabled bool, by, reason string)
	// AgentChanged reports an agent token issued or revoked (op is "issue" or "revoke").
	AgentChanged(op, name, by, reason string)
}

// LogNotifier only logs. It is used when PocketAide is not configured.
type LogNotifier struct{}

func (LogNotifier) ApprovalRequested(d Decision, req Request) {
	slog.Warn("approval requested", "id", d.ID, "action", req.Action, "agent", req.Agent, "experiment", req.Experiment)
}

func (LogNotifier) WritesChanged(enabled bool, by, reason string) {
	slog.Warn("write switch notification", "enabled", enabled, "by", by, "reason", reason)
}

func (LogNotifier) AgentChanged(op, name, by, reason string) {
	slog.Warn("agent token notification", "op", op, "agent", name, "by", by, "reason", reason)
}

// Status is the gateway's state as agents and people see it.
type Status struct {
	WritesEnabled  bool            `json:"writes_enabled"`
	ForcedDisabled bool            `json:"forced_disabled"`
	Currency       string          `json:"currency"`
	Actions        []policy.Action `json:"actions"`
}

// Gateway decides and records every request.
type Gateway struct {
	policy         *policy.Policy
	ledger         *ledger.Ledger
	notifier       Notifier
	forcedDisabled bool

	mu            sync.Mutex
	writesEnabled bool
	webhooks      map[string]bool // payment webhook ids already in the ledger, filled on first use
	executors     map[string]Executor
	agents        map[string]agent // agent name → token hash, replayed from the ledger
	approver      Approver
}

// Register makes action run ex when allowed. Call before serving.
func (g *Gateway) Register(action string, ex Executor) {
	if g.executors == nil {
		g.executors = map[string]Executor{}
	}
	g.executors[action] = ex
}

// Results returns every executor result recorded so far, oldest first.
// Executors use it to rebuild what they made (which experiment owns a product).
func (g *Gateway) Results() []ActionResult {
	var out []ActionResult
	for _, e := range g.ledger.Entries() {
		if e.Type != EntryActionResult {
			continue
		}
		var r ActionResult
		if json.Unmarshal(e.Data, &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

type switchEvent struct {
	Enabled bool   `json:"enabled"`
	By      string `json:"by"`
	Reason  string `json:"reason"`
}

// New builds a gateway. The write switch starts in the state the ledger last
// recorded; a ledger with no switch entry means off. forcedDisabled pins the
// switch off whatever the ledger says (set from the WRITES_FORCE_DISABLED env,
// which lives in Git).
func New(p *policy.Policy, l *ledger.Ledger, n Notifier, forcedDisabled bool) (*Gateway, error) {
	g := &Gateway{policy: p, ledger: l, notifier: n, forcedDisabled: forcedDisabled}
	for _, e := range l.Entries() {
		switch e.Type {
		case EntryWritesSwitch:
			var ev switchEvent
			if err := json.Unmarshal(e.Data, &ev); err != nil {
				return nil, fmt.Errorf("gateway: ledger entry %d: %w", e.Seq, err)
			}
			g.writesEnabled = ev.Enabled
		case EntryAgentToken:
			var ev agentEvent
			if err := json.Unmarshal(e.Data, &ev); err != nil {
				return nil, fmt.Errorf("gateway: ledger entry %d: %w", e.Seq, err)
			}
			g.applyAgent(ev, e.Time)
		}
	}
	return g, nil
}

// ErrForcedDisabled is returned when someone tries to turn writes on while the
// deployment pins them off.
var ErrForcedDisabled = errors.New("gateway: writes are pinned off by WRITES_FORCE_DISABLED")

// SetWrites turns the write switch on or off and records who did it.
func (g *Gateway) SetWrites(enabled bool, by, reason string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if enabled && g.forcedDisabled {
		return ErrForcedDisabled
	}
	if _, err := g.ledger.Append(EntryWritesSwitch, switchEvent{Enabled: enabled, By: by, Reason: reason}); err != nil {
		return err
	}
	g.writesEnabled = enabled
	slog.Warn("write switch changed", "enabled", enabled, "by", by, "reason", reason)
	if g.notifier != nil {
		g.notifier.WritesChanged(enabled, by, reason)
	}
	return nil
}

// Status reports the switch and the action list.
func (g *Gateway) Status() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	return Status{
		WritesEnabled:  g.writesEnabled && !g.forcedDisabled,
		ForcedDisabled: g.forcedDisabled,
		Currency:       g.policy.Currency,
		Actions:        g.policy.Actions,
	}
}

type requestRecord struct {
	Request
	Verdict Verdict `json:"verdict"`
	Rule    string  `json:"rule"`
	Outcome string  `json:"outcome"`
	Detail  string  `json:"detail,omitempty"`
}

// Handle decides one request, records it, and runs its executor when allowed.
// If the request cannot be recorded it is refused: nothing happens without a
// ledger line. The executor runs outside the lock, and its result is recorded
// as a second line (action_result).
func (g *Gateway) Handle(req Request) (Decision, error) {
	ex := g.executors[req.Action]
	var paramErr error
	if ex != nil {
		if amount, err := ex.Amount(req); err != nil {
			paramErr = err
		} else {
			req.Amount = amount
		}
	}

	g.mu.Lock()
	verdict, reason := Decide(g.policy, g.writesEnabled && !g.forcedDisabled, req)
	detail := ""
	if paramErr != nil && verdict != VerdictDeny {
		verdict, reason, detail = VerdictDeny, ReasonInvalidParams, paramErr.Error()
	}
	outcome := OutcomeRefused
	switch {
	case verdict == VerdictAllow && ex != nil:
		outcome = OutcomeExecuting
	case verdict == VerdictAllow:
		outcome = OutcomeNoExecutor
	case verdict == VerdictApproval:
		outcome = OutcomeAwaitingHuman
	}
	e, err := g.ledger.Append(EntryActionRequest, requestRecord{Request: req, Verdict: verdict, Rule: reason, Outcome: outcome, Detail: detail})
	g.mu.Unlock()
	if err != nil {
		return Decision{}, fmt.Errorf("gateway: not recorded, refusing: %w", err)
	}
	d := Decision{ID: e.Seq, Action: req.Action, Verdict: verdict, Reason: reason, Outcome: outcome, Detail: detail}
	if verdict == VerdictApproval {
		// PocketAide's approval pushes by itself; a plain push only when it
		// is not there to ask. Either way a person can decide at /admin/approvals.
		if ownRoute(reason) || personOnly(ex) {
			// Money over a limit, or an action only a person may approve:
			// venture-loop's own page, a push that links to it.
			g.queueOwn(d)
			if g.notifier != nil {
				g.notifier.ApprovalRequested(d, req)
			}
			return d, nil
		}
		asked, final := g.askApprover(d, req)
		if !asked && g.notifier != nil {
			g.notifier.ApprovalRequested(d, req)
		}
		if final != nil {
			return *final, nil
		}
	}
	if outcome != OutcomeExecuting {
		return d, nil
	}
	return g.execute(d, ex, req), nil
}

// Ledger entry type for a daily settlement.
const EntrySettlement = "settlement"

// RecordPayment writes one order webhook to the ledger. A webhook id seen
// before (Polar retries until it gets a 2xx) is not written again; recorded
// says whether this call wrote it.
func (g *Gateway) RecordPayment(p settle.PaymentRecord) (recorded bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.webhooks == nil {
		g.webhooks = map[string]bool{}
		for _, e := range g.ledger.Entries() {
			if e.Type != settle.EntryPayment {
				continue
			}
			var old settle.PaymentRecord
			if json.Unmarshal(e.Data, &old) == nil {
				g.webhooks[old.WebhookID] = true
			}
		}
	}
	if g.webhooks[p.WebhookID] {
		return false, nil
	}
	if _, err := g.ledger.Append(settle.EntryPayment, p); err != nil {
		return false, err
	}
	g.webhooks[p.WebhookID] = true
	return true, nil
}

// Settle computes the settlement for [from, to) from the ledger.
func (g *Gateway) Settle(from, to time.Time) settle.Report {
	return settle.Compute(g.ledger.Entries(), from, to)
}

// RecordDailySettlement writes the settlement of the KST day before now, once.
// It returns false when that day is already recorded.
func (g *Gateway) RecordDailySettlement(now time.Time) (bool, error) {
	from, to := settle.Day(now.In(settle.KST).AddDate(0, 0, -1))
	g.mu.Lock()
	defer g.mu.Unlock()
	entries := g.ledger.Entries()
	for _, e := range entries {
		if e.Type != EntrySettlement {
			continue
		}
		var r settle.Report
		if json.Unmarshal(e.Data, &r) == nil && r.From.Equal(from) {
			return false, nil
		}
	}
	if _, err := g.ledger.Append(EntrySettlement, settle.Compute(entries, from, to)); err != nil {
		return false, err
	}
	return true, nil
}
