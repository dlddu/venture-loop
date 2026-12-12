package gateway

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/settle"
	"github.com/dlddu/venture-loop/policy"
)

func newGateway(t *testing.T, forced bool) (*Gateway, *ledger.Ledger, string) {
	t.Helper()
	p, err := policy.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	g, err := New(p, l, nil, forced)
	if err != nil {
		t.Fatal(err)
	}
	return g, l, path
}

// The phase 1 completion criterion: with the switch off, every write action in
// the policy is refused, and only safety actions pass.
func TestSwitchOffRefusesEveryWriteAction(t *testing.T) {
	g, _, _ := newGateway(t, false)
	if g.Status().WritesEnabled {
		t.Fatal("a fresh ledger must start with writes off")
	}
	for _, a := range g.Status().Actions {
		d, err := g.Handle(Request{Agent: "test", Action: a.Name, Reason: "t"})
		if err != nil {
			t.Fatal(err)
		}
		switch a.Kind {
		case policy.KindWrite:
			if d.Verdict != VerdictDeny || d.Reason != ReasonWritesDisabled {
				t.Errorf("%s: want deny/writes_disabled, got %s/%s", a.Name, d.Verdict, d.Reason)
			}
		case policy.KindSafety:
			if d.Verdict != VerdictAllow {
				t.Errorf("%s: safety action must pass while writes are off, got %s/%s", a.Name, d.Verdict, d.Reason)
			}
		}
	}
}

func TestSwitchOnFollowsPolicy(t *testing.T) {
	g, _, _ := newGateway(t, false)
	if err := g.SetWrites(true, "test", "t"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		action  string
		amount  int64
		verdict Verdict
		reason  string
	}{
		{"experiment.pr", 0, VerdictAllow, ReasonPolicy},
		{"experiment.delete", 0, VerdictApproval, ReasonPolicy},
		{"outreach.new", 0, VerdictDeny, ReasonPolicy},
		{"spend", 0, VerdictAllow, ReasonPolicy},
		{"spend", 1, VerdictDeny, ReasonOverLimit}, // max_amount is 0 until a person sets it
		{"spend", -1, VerdictDeny, ReasonInvalidAmount},
		{"no.such.action", 0, VerdictDeny, ReasonUnknownAction},
	}
	for _, c := range cases {
		d, err := g.Handle(Request{Agent: "test", Action: c.action, Amount: c.amount, Reason: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if d.Verdict != c.verdict || d.Reason != c.reason {
			t.Errorf("%s(%d): want %s/%s, got %s/%s", c.action, c.amount, c.verdict, c.reason, d.Verdict, d.Reason)
		}
	}
}

func TestSwitchSurvivesRestart(t *testing.T) {
	g, l, path := newGateway(t, false)
	g.SetWrites(true, "test", "on")
	l.Close()

	l2, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	p, _ := policy.Load()
	g2, err := New(p, l2, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !g2.Status().WritesEnabled {
		t.Fatal("switch state must come back from the ledger")
	}
}

func TestForcedDisabledWins(t *testing.T) {
	g, _, _ := newGateway(t, true)
	if err := g.SetWrites(true, "test", "t"); !errors.Is(err, ErrForcedDisabled) {
		t.Fatalf("want ErrForcedDisabled, got %v", err)
	}
	d, _ := g.Handle(Request{Agent: "test", Action: "experiment.pr", Reason: "t"})
	if d.Reason != ReasonWritesDisabled {
		t.Fatalf("want writes_disabled, got %s", d.Reason)
	}
}

func TestEveryRequestIsRecorded(t *testing.T) {
	g, l, _ := newGateway(t, false)
	g.Handle(Request{Agent: "a", Action: "experiment.pr", Reason: "t"})
	g.Handle(Request{Agent: "a", Action: "no.such.action", Reason: "t"})
	n := 0
	for _, e := range l.Entries() {
		if e.Type == EntryActionRequest {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want 2 recorded requests, got %d", n)
	}
}

type recordingNotifier struct {
	approvals []string
	switches  []bool
}

func (r *recordingNotifier) ApprovalRequested(d Decision, req Request) {
	r.approvals = append(r.approvals, req.Action)
}

func (r *recordingNotifier) AgentChanged(op, name, by, reason string) {}

func (r *recordingNotifier) WritesChanged(enabled bool, by, reason string) {
	r.switches = append(r.switches, enabled)
}

func TestNotifierHearsApprovalsAndSwitch(t *testing.T) {
	g, _, _ := newGateway(t, false)
	n := &recordingNotifier{}
	g.notifier = n
	g.SetWrites(true, "test", "on")
	g.Handle(Request{Agent: "a", Action: "experiment.delete", Reason: "t"})
	g.Handle(Request{Agent: "a", Action: "experiment.pr", Reason: "t"})
	g.SetWrites(false, "test", "off")
	if len(n.approvals) != 1 || n.approvals[0] != "experiment.delete" {
		t.Fatalf("approvals: %v", n.approvals)
	}
	if len(n.switches) != 2 || !n.switches[0] || n.switches[1] {
		t.Fatalf("switches: %v", n.switches)
	}
}

func TestDailySettlementOnce(t *testing.T) {
	g, l, _ := newGateway(t, false)
	now := time.Date(2026, 12, 13, 4, 0, 0, 0, settle.KST)
	if ok, err := g.RecordDailySettlement(now); !ok || err != nil {
		t.Fatalf("first: ok=%v err=%v", ok, err)
	}
	if ok, _ := g.RecordDailySettlement(now.Add(time.Hour)); ok {
		t.Fatal("the same day must not be settled twice")
	}
	n := 0
	for _, e := range l.Entries() {
		if e.Type == EntrySettlement {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("want 1 settlement entry, got %d", n)
	}
}

func TestRecordPaymentIdempotent(t *testing.T) {
	g, l, path := newGateway(t, false)
	p := settle.PaymentRecord{WebhookID: "evt_1", Type: "order.paid", Experiment: "exp-a", Currency: "usd", NetAmount: 100}
	if ok, _ := g.RecordPayment(p); !ok {
		t.Fatal("first delivery must be recorded")
	}
	if ok, _ := g.RecordPayment(p); ok {
		t.Fatal("a retry must not be recorded")
	}
	// after a restart the id is still known
	l.Close()
	l2, _ := ledger.Open(path)
	defer l2.Close()
	pol, _ := policy.Load()
	g2, _ := New(pol, l2, nil, false)
	if ok, _ := g2.RecordPayment(p); ok {
		t.Fatal("a retry after restart must not be recorded")
	}
}

func TestAgentTokens(t *testing.T) {
	g, l, path := newGateway(t, false)
	tok, err := g.IssueAgent("ops", "admin", "test")
	if err != nil {
		t.Fatal(err)
	}
	if name, ok := g.AgentFor(tok); !ok || name != "ops" {
		t.Fatalf("issued token: %q %v", name, ok)
	}
	for _, e := range l.Entries() {
		if strings.Contains(string(e.Data), tok) {
			t.Fatal("the token itself must not reach the ledger")
		}
	}
	if _, err := g.IssueAgent("Bad Name", "admin", "test"); !errors.Is(err, ErrBadAgentName) {
		t.Fatalf("bad name: %v", err)
	}

	// replacing a token stops the old one
	tok2, _ := g.IssueAgent("ops", "admin", "rotate")
	if _, ok := g.AgentFor(tok); ok {
		t.Fatal("old token must stop after a new one is issued")
	}
	// survives a restart
	l.Close()
	l2, _ := ledger.Open(path)
	defer l2.Close()
	pol, _ := policy.Load()
	g2, _ := New(pol, l2, nil, false)
	if name, ok := g2.AgentFor(tok2); !ok || name != "ops" {
		t.Fatal("token must survive a restart")
	}
	if err := g2.RevokeAgent("ops", "admin", "done"); err != nil {
		t.Fatal(err)
	}
	if _, ok := g2.AgentFor(tok2); ok {
		t.Fatal("revoked token must stop")
	}
	if err := g2.RevokeAgent("ops", "admin", "again"); !errors.Is(err, ErrUnknownAgent) {
		t.Fatalf("revoking twice: %v", err)
	}
	if len(g2.Agents()) != 0 {
		t.Fatal("no agents left")
	}
}
