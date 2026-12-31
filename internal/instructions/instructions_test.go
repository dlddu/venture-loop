package instructions

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/policy"
)

func open(t *testing.T, path string) *Desk {
	t.Helper()
	pol, _ := policy.Load()
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	g, _ := gateway.New(pol, l, nil, false)
	return &Desk{GW: g}
}

func TestInstructionLifecycleSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.jsonl")
	d := open(t, path)
	i, err := d.Give("  원인을 찾아 고쳐라\r\n끝나면 확인  ", "owner:x")
	if err != nil {
		t.Fatal(err)
	}
	if i.Text != "원인을 찾아 고쳐라\n끝나면 확인" || i.State != StateOpen || i.By != "owner:x" {
		t.Fatalf("given: %+v", i)
	}
	if _, err := d.Report("run-7", i.ID, StateProgress, "PR #11 을 열었다"); err != nil {
		t.Fatal(err)
	}
	if op, _ := d.Split(5); len(op) != 1 || op[0].State != StateProgress || op[0].Agent != "run-7" {
		t.Fatalf("progress must stay open: %+v", op)
	}
	if _, err := d.Report("run-8", i.ID, StateDone, "사이트가 뜬 것을 확인했다"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Report("run-9", i.ID, StateProgress, "다시"); err != ErrNotOpen {
		t.Fatalf("report on a finished one: %v", err)
	}
	if _, err := d.Cancel(i.ID, "owner:x"); err != ErrNotOpen {
		t.Fatalf("cancel a finished one: %v", err)
	}
	op, closed := open(t, path).Split(5)
	if len(op) != 0 || len(closed) != 1 || closed[0].State != StateDone || closed[0].Note != "사이트가 뜬 것을 확인했다" || closed[0].Agent != "run-8" {
		t.Fatalf("after restart: %+v %+v", op, closed)
	}
}

func TestCancelAfterProgress(t *testing.T) {
	d := open(t, filepath.Join(t.TempDir(), "l.jsonl"))
	i, _ := d.Give("하나", "owner:x")
	d.Report("run-1", i.ID, StateProgress, "시작")
	if _, err := d.Cancel(i.ID, "owner:x"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Report("run-2", i.ID, StateDone, "끝"); err != ErrNotOpen {
		t.Fatalf("report on a cancelled one: %v", err)
	}
	if _, closed := d.Split(5); len(closed) != 1 || closed[0].State != StateCancelled {
		t.Fatalf("cancelled: %+v", closed)
	}
}

func TestLimitsAndChecks(t *testing.T) {
	d := open(t, filepath.Join(t.TempDir(), "l.jsonl"))
	for _, bad := range []string{"", " \n ", strings.Repeat("가", MaxText+1)} {
		if _, err := d.Give(bad, "owner:x"); err == nil {
			t.Fatalf("accepted %.10q", bad)
		}
	}
	first, err := d.Give(strings.Repeat("가", MaxText), "owner:x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Give(first.Text, "owner:x"); err == nil {
		t.Fatal("same instruction twice")
	}
	for n := 1; n < MaxOpen; n++ {
		if _, err := d.Give(strings.Repeat("나", n), "owner:x"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Give("하나 더", "owner:x"); err == nil {
		t.Fatal("over the limit")
	}
	for _, c := range []struct{ state, note string }{{"open", "x"}, {"cancelled", "x"}, {"", "x"}, {StateDone, " "}, {StateDone, strings.Repeat("가", MaxNote+1)}} {
		if _, err := d.Report("run-1", first.ID, c.state, c.note); err == nil {
			t.Fatalf("accepted report %q %.10q", c.state, c.note)
		}
	}
	if _, err := d.Report("run-1", 999, StateDone, "x"); err != ErrNotOpen {
		t.Fatalf("unknown id: %v", err)
	}
}
