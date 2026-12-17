package report

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/settle"
	"github.com/dlddu/venture-loop/policy"
)

type fakeGH struct {
	prs     map[int]PRInfo
	kinds   map[int]string
	revert  map[int]bool
	created []string
}

func (f *fakeGH) PR(ctx context.Context, n int) (PRInfo, error)        { return f.prs[n], nil }
func (f *fakeGH) IssueKind(ctx context.Context, n int) (string, error) { return f.kinds[n], nil }
func (f *fakeGH) Reverted(ctx context.Context, since time.Time) (map[int]bool, error) {
	return f.revert, nil
}
func (f *fakeGH) CreateIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	f.created = append(f.created, title+"\n"+body)
	return 77, nil
}

func TestWeeklyReportExcludesRehearsal(t *testing.T) {
	pol, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	g, _ := gateway.New(pol, l, nil, false)
	now := time.Now().Add(time.Hour)
	g.Record("smoke_track", map[string]any{"pr": 7, "experiment": "x", "by": "owner", "reason": "smoke revert rehearsal"})
	g.Record("smoke_result", map[string]any{"pr": 7, "experiment": "x", "outcome": "revert"})
	g.Record("smoke_result", map[string]any{"pr": 8, "experiment": "x", "outcome": "pass"})
	g.Record("smoke_result", map[string]any{"pr": 9, "experiment": "x", "outcome": "pass"})
	r := &Reporter{GW: g, GH: &fakeGH{}, Loc: settle.KST}
	body, err := r.Build(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"통과 2, 되돌림 0, 일시정지 0",
		"누적 배포 확인 실패율: 0/2 (0%)",
		"리허설·수동 등록: 되돌림 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, "되돌림·일시정지가 있었다") {
		t.Errorf("rehearsal flagged as defect:\n%s", body)
	}
}

func TestWeeklyReport(t *testing.T) {
	pol, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	g, _ := gateway.New(pol, l, nil, false)
	// the coming Monday 09:30 KST: ledger lines written now fall in its week
	now := time.Now().In(settle.KST)
	now = time.Date(now.Year(), now.Month(), now.Day(), 9, 30, 0, 0, settle.KST)
	for now.Weekday() != time.Monday || !now.After(time.Now()) {
		now = now.Add(24 * time.Hour)
	}
	day := now.Add(-24 * time.Hour)
	rec := func(v any) { g.Record("dev_run", v) }
	// issue 1 (bug): PR 10 merged without edits; issue 2 (maintenance): PR 11 merged with a person's commit, reverted
	// issue 3 (bug): stuck
	for _, ev := range []map[string]any{
		{"op": "start", "at": day, "run": 1, "issue": 1, "attempt": 1},
		{"op": "end", "at": day, "run": 1, "issue": 1, "attempt": 1, "outcome": "pr", "pr": 10, "cost_usd": 0.5},
		{"op": "start", "at": day, "run": 2, "issue": 2, "attempt": 1},
		{"op": "end", "at": day, "run": 2, "issue": 2, "attempt": 1, "outcome": "pr", "pr": 11, "cost_usd": 0.25},
		{"op": "start", "at": day, "run": 3, "issue": 3, "attempt": 1},
		{"op": "end", "at": day, "run": 3, "issue": 3, "attempt": 1, "outcome": "checks", "cost_usd": 0.25},
	} {
		rec(ev)
	}
	g.Record("smoke_result", map[string]any{"pr": 4, "experiment": "x", "outcome": "pass"})
	g.Record("smoke_result", map[string]any{"pr": 5, "experiment": "x", "outcome": "revert"})
	gh := &fakeGH{
		prs:    map[int]PRInfo{10: {Merged: true, MergedAt: day}, 11: {Merged: true, MergedAt: day, HumanCommits: 1}},
		kinds:  map[int]string{1: "bugfix", 2: "maintenance", 3: "bugfix"},
		revert: map[int]bool{11: true},
	}
	r := &Reporter{GW: g, GH: gh, Loc: settle.KST, Weekday: time.Monday, Hour: 9, Now: func() time.Time { return now }}
	r.Tick(context.Background())
	if len(gh.created) != 1 {
		t.Fatalf("one report: %d", len(gh.created))
	}
	body := gh.created[0]
	for _, want := range []string{
		"주간 리포트 " + week(now),
		"| bugfix | 2 | 1 | 1 | 1/1 (100%) | 0 | 1 | 0.75 (0.75/머지) | 1 |",
		"| maintenance | 1 | 1 | 1 | 0/1 (0%) | 1 | 0 | 0.25 (0.25/머지) | 0 |",
		"되돌림 1", "bugfix: L0→L1 까지 연속 무수정 1/20",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
	r.Tick(context.Background())
	if len(gh.created) != 1 {
		t.Fatal("one report a week")
	}
	r.Now = func() time.Time { return now.Add(-2 * time.Hour) } // Monday 07:30
	r2 := &Reporter{GW: g, GH: &fakeGH{}, Loc: settle.KST, Weekday: time.Monday, Hour: 9, Now: func() time.Time { return now.Add(24 * time.Hour) }}
	r2.Tick(context.Background())
	if len(r2.GH.(*fakeGH).created) != 0 {
		t.Fatal("only on the day")
	}
}
