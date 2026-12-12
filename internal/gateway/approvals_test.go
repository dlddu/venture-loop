package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// fakeExec records runs.
type fakeExec struct{ runs int }

func (f *fakeExec) Amount(req Request) (int64, error) { return req.Amount, nil }
func (f *fakeExec) Execute(ctx context.Context, id int64, req Request) (json.RawMessage, error) {
	f.runs++
	return json.RawMessage(`{"ok":true}`), nil
}

// fakeApprover answers with a fixed state at creation and a settable one later.
type fakeApprover struct{ atCreate, later string }

func (a *fakeApprover) Request(ctx context.Context, d Decision, req Request) (string, string, error) {
	return "ticket-1", a.atCreate, nil
}
func (a *fakeApprover) Status(ctx context.Context, id string) (string, error) { return a.later, nil }

// experiment.delete is an approval action in the policy.
func approvalReq() Request {
	return Request{Agent: "ops", Action: "experiment.delete", Experiment: "x", Reason: "test"}
}

func TestApprovalPolledThenExecuted(t *testing.T) {
	g, _, _ := newGateway(t, false)
	g.SetWrites(true, "t", "t")
	ex := &fakeExec{}
	g.Register("experiment.delete", ex)
	ap := &fakeApprover{atCreate: ApprovalPending, later: ApprovalPending}
	g.SetApprover(ap)

	d, _ := g.Handle(approvalReq())
	if d.Outcome != OutcomeAwaitingHuman || ex.runs != 0 {
		t.Fatalf("must wait: %+v runs=%d", d, ex.runs)
	}
	if p := g.Pending(); len(p) != 1 || p[0].Ticket != "ticket-1" {
		t.Fatalf("pending: %+v", p)
	}
	g.PollApprovals(context.Background())
	if ex.runs != 0 {
		t.Fatal("still pending, must not run")
	}
	ap.later = ApprovalApproved
	g.PollApprovals(context.Background())
	if ex.runs != 1 || len(g.Pending()) != 0 {
		t.Fatalf("approved: runs=%d pending=%d", ex.runs, len(g.Pending()))
	}
	g.PollApprovals(context.Background())
	if ex.runs != 1 {
		t.Fatal("an approval runs once")
	}
}

func TestApprovalRejectedOrSwitchedOff(t *testing.T) {
	g, _, _ := newGateway(t, false)
	g.SetWrites(true, "t", "t")
	ex := &fakeExec{}
	g.Register("experiment.delete", ex)

	d, _ := g.Handle(approvalReq())
	if got, _ := g.DecideApproval(d.ID, false, "owner", "no"); got.Outcome != OutcomeRefused {
		t.Fatalf("rejected: %+v", got)
	}
	if _, err := g.DecideApproval(d.ID, true, "owner", ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("decided twice: %v", err)
	}

	// approved after the switch went off: still refused
	d, _ = g.Handle(approvalReq())
	g.SetWrites(false, "t", "t")
	got, _ := g.DecideApproval(d.ID, true, "owner", "")
	if got.Verdict != VerdictDeny || got.Reason != ReasonWritesDisabled || ex.runs != 0 {
		t.Fatalf("switch off wins: %+v runs=%d", got, ex.runs)
	}
}

func TestAutoApprovalIsRecordedAsSuch(t *testing.T) {
	g, l, _ := newGateway(t, false)
	g.SetWrites(true, "t", "t")
	ex := &fakeExec{}
	g.Register("experiment.delete", ex)
	g.SetApprover(&fakeApprover{atCreate: ApprovalApproved})

	d, _ := g.Handle(approvalReq())
	if d.Outcome != OutcomeDone || ex.runs != 1 {
		t.Fatalf("auto-approved runs at once: %+v runs=%d", d, ex.runs)
	}
	found := false
	for _, e := range l.Entries() {
		var a approvalDecided
		if e.Type == EntryApprovalDecided && json.Unmarshal(e.Data, &a) == nil && a.By == "pocket-aide (auto)" {
			found = true
		}
	}
	if !found {
		t.Fatal("the ledger must say no person looked at it")
	}
}
