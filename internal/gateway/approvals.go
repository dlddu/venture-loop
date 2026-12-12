package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"
)

// A request the policy sends to a person waits in the ledger (its
// action_request line has outcome awaiting_human) until someone decides. The
// decision is an approval_decided line; an approved request then runs like an
// allowed one, re-checked against the switch and the policy's deny and limits
// as they stand at that moment.
const (
	EntryApprovalRequested = "approval_requested"
	EntryApprovalDecided   = "approval_decided"
)

// Approval states an Approver reports (PocketAide's words).
const (
	ApprovalPending  = "PENDING"
	ApprovalApproved = "APPROVED"
	ApprovalRejected = "REJECTED"
	ApprovalExpired  = "EXPIRED"
)

// Approver asks a person outside the gateway (PocketAide) and reports back.
type Approver interface {
	// Request opens an approval and returns its id and its state right after
	// creation: an approver with automatic answers may already have decided.
	Request(ctx context.Context, d Decision, req Request) (id, status string, err error)
	// Status reports an approval's state.
	Status(ctx context.Context, id string) (string, error)
}

// Where a waiting request is answered.
const (
	// RouteOwn: venture-loop's own approval page (behind the owner's login).
	// Money over a limit goes here, never to an approver with automatic answers.
	RouteOwn = "venture-loop"
	// RoutePocketAide: PocketAide's general approvals.
	RoutePocketAide = "pocket-aide"
)

type approvalRequested struct {
	RequestID int64  `json:"request_id"`
	Route     string `json:"route,omitempty"`
	Ticket    string `json:"ticket,omitempty"`
	Status    string `json:"status,omitempty"`
}

type approvalDecided struct {
	RequestID int64  `json:"request_id"`
	Approved  bool   `json:"approved"`
	By        string `json:"by"`
	Reason    string `json:"reason,omitempty"`
}

// Pending is a request waiting for a person.
type Pending struct {
	ID      int64     `json:"id"`
	Time    time.Time `json:"time"`
	Request Request   `json:"request"`
	Rule    string    `json:"rule"`
	Route   string    `json:"route,omitempty"`
	Ticket  string    `json:"ticket,omitempty"`
}

// ErrNotPending is returned when deciding a request that is not waiting.
var ErrNotPending = errors.New("gateway: no such request waiting for a person")

// SetApprover makes approval requests go to a.
func (g *Gateway) SetApprover(a Approver) { g.approver = a }

// ownRoute says which waiting requests venture-loop's own page answers: an
// amount over the action's approval limit (a price, a spend). Those must be
// seen by a person, so they never go to an approver that may answer by itself.
func ownRoute(rule string) bool { return rule == ReasonOverApproval }

// queueOwn records that a request waits on venture-loop's own approval page.
func (g *Gateway) queueOwn(d Decision) {
	g.mu.Lock()
	_, err := g.ledger.Append(EntryApprovalRequested, approvalRequested{RequestID: d.ID, Route: RouteOwn})
	g.mu.Unlock()
	if err != nil {
		slog.Error("approval route not recorded", "request", d.ID, "error", err)
	}
}

// pendingLocked lists waiting requests; callers hold g.mu.
func (g *Gateway) pendingLocked() map[int64]*Pending {
	out := map[int64]*Pending{}
	for _, e := range g.ledger.Entries() {
		switch e.Type {
		case EntryActionRequest:
			var r requestRecord
			if json.Unmarshal(e.Data, &r) == nil && r.Outcome == OutcomeAwaitingHuman {
				out[e.Seq] = &Pending{ID: e.Seq, Time: e.Time, Request: r.Request, Rule: r.Rule}
			}
		case EntryApprovalRequested:
			var a approvalRequested
			if json.Unmarshal(e.Data, &a) == nil && out[a.RequestID] != nil {
				out[a.RequestID].Ticket = a.Ticket
				out[a.RequestID].Route = a.Route
			}
		case EntryApprovalDecided:
			var a approvalDecided
			if json.Unmarshal(e.Data, &a) == nil {
				delete(out, a.RequestID)
			}
		}
	}
	return out
}

// Pending lists the requests waiting for a person, oldest first.
func (g *Gateway) Pending() []Pending {
	g.mu.Lock()
	m := g.pendingLocked()
	g.mu.Unlock()
	out := make([]Pending, 0, len(m))
	for _, p := range m {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// askApprover opens the approval for a request that just got VerdictApproval.
// asked is false when no approver took it (the caller then pushes a plain
// notification, and a person can still decide at /admin/approvals). When the
// approver answered at once, final is the decision as it now stands.
func (g *Gateway) askApprover(d Decision, req Request) (asked bool, final *Decision) {
	if g.approver == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ticket, status, err := g.approver.Request(ctx, d, req)
	if err != nil {
		slog.Error("approval request failed", "request", d.ID, "error", err)
		return false, nil
	}
	g.mu.Lock()
	_, err = g.ledger.Append(EntryApprovalRequested, approvalRequested{RequestID: d.ID, Route: RoutePocketAide, Ticket: ticket, Status: status})
	g.mu.Unlock()
	if err != nil {
		slog.Error("approval request not recorded", "request", d.ID, "error", err)
	}
	if status != ApprovalPending {
		return true, g.settleTicket(d.ID, status, true)
	}
	return true, nil
}

// PollApprovals asks the approver about every waiting request once.
func (g *Gateway) PollApprovals(ctx context.Context) {
	if g.approver == nil {
		return
	}
	for _, p := range g.Pending() {
		if p.Route != RoutePocketAide || p.Ticket == "" {
			continue
		}
		status, err := g.approver.Status(ctx, p.Ticket)
		if err != nil {
			slog.Warn("approval poll failed", "request", p.ID, "error", err)
			continue
		}
		if status != ApprovalPending {
			if d := g.settleTicket(p.ID, status, false); d != nil {
				slog.Info("approval settled", "request", p.ID, "status", status, "outcome", d.Outcome)
			}
		}
	}
}

func (g *Gateway) settleTicket(id int64, status string, atCreation bool) *Decision {
	by := "pocket-aide"
	if atCreation {
		// Decided by the approver's automatic answer, not by a person
		// looking at this request. Recorded as such.
		by = "pocket-aide (auto)"
	}
	var d Decision
	var err error
	switch status {
	case ApprovalApproved:
		d, err = g.DecideApproval(id, true, by, "")
	case ApprovalRejected:
		d, err = g.DecideApproval(id, false, by, "rejected")
	case ApprovalExpired:
		d, err = g.DecideApproval(id, false, by, "expired")
	default:
		err = fmt.Errorf("unknown approval status %q", status)
	}
	if err != nil {
		if !errors.Is(err, ErrNotPending) {
			slog.Error("approval not settled", "request", id, "status", status, "error", err)
		}
		return nil
	}
	return &d
}

// DecideApproval records a person's answer to a waiting request. An approved
// request runs now: the switch, the policy's deny and its hard limits still
// apply (only the "ask a person" step is satisfied).
func (g *Gateway) DecideApproval(id int64, approved bool, by, reason string) (Decision, error) {
	if by == "" {
		return Decision{}, errors.New("gateway: by is required")
	}
	g.mu.Lock()
	p, ok := g.pendingLocked()[id]
	if !ok {
		g.mu.Unlock()
		return Decision{}, ErrNotPending
	}
	_, err := g.ledger.Append(EntryApprovalDecided, approvalDecided{RequestID: id, Approved: approved, By: by, Reason: reason})
	writes := g.writesEnabled && !g.forcedDisabled
	g.mu.Unlock()
	if err != nil {
		return Decision{}, fmt.Errorf("gateway: decision not recorded: %w", err)
	}
	req := p.Request
	d := Decision{ID: id, Action: req.Action, Verdict: VerdictApproval, Reason: p.Rule}
	if !approved {
		d.Verdict, d.Outcome, d.Detail = VerdictDeny, OutcomeRefused, "not approved: "+reason
		return d, nil
	}
	verdict, rule := Decide(g.policy, writes, req)
	if verdict == VerdictDeny {
		// Something changed since the request (switch off, limit lowered).
		d.Verdict, d.Reason, d.Outcome = VerdictDeny, rule, OutcomeRefused
		g.recordResult(ActionResult{RequestID: id, Action: req.Action, Experiment: req.Experiment, Error: "approved but now refused: " + rule})
		return d, nil
	}
	d.Verdict = VerdictAllow
	ex := g.executors[req.Action]
	if ex == nil {
		d.Outcome = OutcomeNoExecutor
		return d, nil
	}
	return g.execute(d, ex, req), nil
}

func (g *Gateway) recordResult(r ActionResult) {
	g.mu.Lock()
	_, err := g.ledger.Append(EntryActionResult, r)
	g.mu.Unlock()
	if err != nil {
		// The action happened but its result is not in the ledger. Say so
		// loudly; the request line already shows it was allowed.
		slog.Error("action result not recorded", "request", r.RequestID, "action", r.Action, "error", err)
	}
}

// execute runs ex for an allowed request and records the result.
func (g *Gateway) execute(d Decision, ex Executor, req Request) Decision {
	ctx, cancel := context.WithTimeout(context.Background(), ExecuteTimeout)
	defer cancel()
	res, execErr := ex.Execute(ctx, d.ID, req)
	r := ActionResult{RequestID: d.ID, Action: req.Action, Experiment: req.Experiment, OK: execErr == nil, Result: res}
	if execErr != nil {
		r.Error = execErr.Error()
	}
	g.recordResult(r)
	if execErr != nil {
		d.Outcome, d.Detail = OutcomeFailed, execErr.Error()
		return d
	}
	d.Outcome, d.Result = OutcomeDone, res
	return d
}
