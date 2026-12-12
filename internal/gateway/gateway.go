// Package gateway is the single place where AI agents ask to change anything.
//
// Phase 1 has no executors: an allowed request is recorded and answered
// "no_executor". Executors (GitHub PRs, pausing an experiment, cards) are
// added in later phases behind the same Decide call.
package gateway

import (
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
	EntryWritesSwitch  = "writes_switch"
)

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
}

// Outcomes recorded with a decision.
const (
	OutcomeRefused       = "refused"
	OutcomeNoExecutor    = "no_executor"
	OutcomeAwaitingHuman = "awaiting_human"
)

// Notifier tells a person what needs them: a decision waiting, or the write
// switch moving. Implementations must not block (internal/notify sends in the
// background).
type Notifier interface {
	ApprovalRequested(d Decision, req Request)
	WritesChanged(enabled bool, by, reason string)
}

// LogNotifier only logs. It is used when PocketAide is not configured.
type LogNotifier struct{}

func (LogNotifier) ApprovalRequested(d Decision, req Request) {
	slog.Warn("approval requested", "id", d.ID, "action", req.Action, "agent", req.Agent, "experiment", req.Experiment)
}

func (LogNotifier) WritesChanged(enabled bool, by, reason string) {
	slog.Warn("write switch notification", "enabled", enabled, "by", by, "reason", reason)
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
		if e.Type != EntryWritesSwitch {
			continue
		}
		var ev switchEvent
		if err := json.Unmarshal(e.Data, &ev); err != nil {
			return nil, fmt.Errorf("gateway: ledger entry %d: %w", e.Seq, err)
		}
		g.writesEnabled = ev.Enabled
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
}

// Handle decides one request and records it. If the record cannot be written
// the request is refused: nothing happens without a ledger line.
func (g *Gateway) Handle(req Request) (Decision, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	verdict, reason := Decide(g.policy, g.writesEnabled && !g.forcedDisabled, req)
	outcome := OutcomeRefused
	switch verdict {
	case VerdictAllow:
		outcome = OutcomeNoExecutor
	case VerdictApproval:
		outcome = OutcomeAwaitingHuman
	}
	e, err := g.ledger.Append(EntryActionRequest, requestRecord{Request: req, Verdict: verdict, Rule: reason, Outcome: outcome})
	if err != nil {
		return Decision{}, fmt.Errorf("gateway: not recorded, refusing: %w", err)
	}
	d := Decision{ID: e.Seq, Action: req.Action, Verdict: verdict, Reason: reason, Outcome: outcome}
	if verdict == VerdictApproval && g.notifier != nil {
		g.notifier.ApprovalRequested(d, req)
	}
	return d, nil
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
