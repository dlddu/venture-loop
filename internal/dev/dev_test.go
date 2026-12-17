package dev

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

type fakeRepo struct {
	issues   []Issue
	on       map[int]map[string]bool
	labels   map[int][]string
	comments map[int][]string
	opened   []string
	pushed   []string
	ci       map[string]CI
	merged   map[int]bool
}

func newRepo() *fakeRepo {
	return &fakeRepo{on: map[int]map[string]bool{}, labels: map[int][]string{}, comments: map[int][]string{}, ci: map[string]CI{}, merged: map[int]bool{}}
}

// ReadyIssues lists the issues whose agent:ready label is on, like GitHub.
func (f *fakeRepo) ReadyIssues(ctx context.Context) ([]Issue, error) {
	var out []Issue
	for _, is := range f.issues {
		if f.on[is.Number][LabelReady] {
			out = append(out, is)
		}
	}
	return out, nil
}
func (f *fakeRepo) ready(n int) {
	if f.on[n] == nil {
		f.on[n] = map[string]bool{}
	}
	f.on[n][LabelReady] = true
}
func (f *fakeRepo) Labels(ctx context.Context, issue int, add, remove []string) error {
	f.labels[issue] = append(f.labels[issue], "+"+strings.Join(add, ","), "-"+strings.Join(remove, ","))
	if f.on[issue] == nil {
		f.on[issue] = map[string]bool{}
	}
	for _, l := range add {
		f.on[issue][l] = true
	}
	for _, l := range remove {
		delete(f.on[issue], l)
	}
	return nil
}
func (f *fakeRepo) Comment(ctx context.Context, issue int, body string) error {
	f.comments[issue] = append(f.comments[issue], body)
	return nil
}
func (f *fakeRepo) OpenPR(ctx context.Context, base, branch, title, body string, files []File) (int, string, string, error) {
	f.opened = append(f.opened, branch+" "+base+" "+title)
	return 40, "https://github.com/dlddu/venture-loop/pull/40", "head1", nil
}
func (f *fakeRepo) Push(ctx context.Context, branch, msg string, files []File) (string, error) {
	f.pushed = append(f.pushed, branch)
	return "head2", nil
}
func (f *fakeRepo) CI(ctx context.Context, sha string) (CI, error) { return f.ci[sha], nil }
func (f *fakeRepo) PRState(ctx context.Context, n int) (bool, bool, error) {
	return f.merged[n], f.merged[n], nil
}

type fakeLauncher struct {
	started []Spec
	status  Status
}

func (f *fakeLauncher) Start(ctx context.Context, s Spec) error {
	f.started = append(f.started, s)
	return nil
}
func (f *fakeLauncher) Check(ctx context.Context, job string) (Status, error) {
	return f.status, nil
}

type env struct {
	r      *Runner
	repo   *fakeRepo
	jobs   *fakeLauncher
	now    time.Time
	gw     *gateway.Gateway
	pushes []string
}

func setup(t *testing.T) *env {
	t.Helper()
	pol, err := policy.Load()
	if err != nil {
		t.Fatal(err)
	}
	l, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	g, err := gateway.New(pol, l, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	g.SetWrites(true, "t", "t")
	e := &env{repo: newRepo(), jobs: &fakeLauncher{}, gw: g,
		now: time.Date(2026, 12, 14, 6, 10, 0, 0, settle.KST)}
	e.r = &Runner{GW: g, Repo: e.repo, Launcher: e.jobs,
		Cfg:  Config{Loc: settle.KST, Hours: []int{6, 7, 8}, DailyCap: 3, Deadline: 30 * time.Minute, Model: "sonnet"},
		Now:  func() time.Time { return e.now },
		Push: func(title, body string) { e.pushes = append(e.pushes, title) }}
	e.repo.issues = []Issue{{Number: 5, Title: "fix log", Body: "the warning is wrong", Kind: "bug"}}
	e.repo.ready(5)
	return e
}

func (e *env) tick() { e.r.Tick(context.Background()) }

func TestIssueToPRThenCIPasses(t *testing.T) {
	e := setup(t)
	e.tick()
	if len(e.jobs.started) != 1 {
		t.Fatalf("one run starts: %+v", e.jobs.started)
	}
	s := e.jobs.started[0]
	if s.Issue != 5 || s.Attempt != 1 || s.Branch != "" || !strings.Contains(s.Task, "재현 테스트") || !strings.Contains(s.Task, "<issue>") {
		t.Fatalf("spec: %+v", s)
	}
	e.tick() // still running
	if len(e.jobs.started) != 1 {
		t.Fatal("one at a time")
	}
	e.jobs.status = Status{Done: true, ChecksOK: true, Base: "base1", Report: "요약: 경고 문구 고침\n바꾼 것: main.go",
		Files: []File{{Path: "main.go", ContentBase64: "eA=="}}}
	e.tick()
	if len(e.repo.opened) != 1 || !strings.HasPrefix(e.repo.opened[0], "agent/issue-5-run-1 base1 agent(#5): fix log") {
		t.Fatalf("pr: %v", e.repo.opened)
	}
	runs := e.r.Runs()
	if runs[0].Outcome != OutcomePR || runs[0].PR != 40 {
		t.Fatalf("runs: %+v", runs)
	}
	// CI pending: nothing; the issue is in flight, so it is not started again
	e.tick()
	if len(e.jobs.started) != 1 {
		t.Fatalf("in-flight issue started again: %+v", e.jobs.started)
	}
	e.repo.ci["head1"] = CI{Done: true, Passed: true}
	e.tick()
	if c := e.repo.comments[5]; len(c) != 2 || !strings.Contains(c[1], "CI 통과") {
		t.Fatalf("comments: %v", c)
	}
}

func TestPRTitleIsIssueTitleOnOneLine(t *testing.T) {
	e := setup(t)
	long := strings.Repeat("긴제목", 60)
	e.repo.issues[0].Title = long
	e.tick()
	e.jobs.status = Status{Done: true, ChecksOK: true, Base: "b", Report: "요약: " + strings.Repeat("가", 200) + "\n바꾼 것: x",
		Files: []File{{Path: "a.go", ContentBase64: "eA=="}}}
	e.tick()
	if len(e.repo.opened) != 1 {
		t.Fatalf("opened: %v", e.repo.opened)
	}
	title := strings.TrimPrefix(e.repo.opened[0], "agent/issue-5-run-1 b ")
	if strings.ContainsAny(title, "\r\n") || strings.Contains(title, "잘림") {
		t.Fatalf("title: %q", title)
	}
	want := "agent(#5): " + string([]rune(long)[:120-1]) + "…"
	if title != want {
		t.Fatalf("title %q, want %q", title, want)
	}
}

func TestCIFailureGetsOneFixThenStuck(t *testing.T) {
	e := setup(t)
	e.tick()
	e.jobs.status = Status{Done: true, ChecksOK: true, Base: "b", Files: []File{{Path: "a.go", ContentBase64: "eA=="}}}
	e.tick()
	e.repo.ci["head1"] = CI{Done: true, Summary: "### unit: failure\n- a.go:3 boom"}
	e.tick()
	if len(e.jobs.started) != 2 {
		t.Fatalf("a fix run: %+v", e.jobs.started)
	}
	fix := e.jobs.started[1]
	if fix.Attempt != 2 || fix.Branch != "agent/issue-5-run-1" || !strings.Contains(fix.Task, "boom") {
		t.Fatalf("fix spec: %+v", fix)
	}
	e.jobs.status = Status{Done: true, ChecksOK: true, Base: "head1", Files: []File{{Path: "a.go", ContentBase64: "eQ=="}}}
	e.tick()
	if len(e.repo.pushed) != 1 || e.repo.pushed[0] != "agent/issue-5-run-1" {
		t.Fatalf("pushed: %v", e.repo.pushed)
	}
	e.repo.ci["head2"] = CI{Done: true, Summary: "still failing"}
	e.tick()
	if len(e.jobs.started) != 2 {
		t.Fatal("no third run")
	}
	if l := strings.Join(e.repo.labels[5], " "); !strings.Contains(l, "+"+LabelStuck) {
		t.Fatalf("stuck: %s", l)
	}
	if len(e.pushes) != 1 {
		t.Fatalf("stuck is pushed: %v", e.pushes)
	}
	e.tick()
	if len(e.jobs.started) != 2 || len(e.pushes) != 1 {
		t.Fatal("a stuck issue stays put")
	}
}

func TestNoPRWhenChecksFailOrNothingChanged(t *testing.T) {
	for name, st := range map[string]Status{
		"checks":    {Done: true, ChecksOK: false, Files: []File{{Path: "a.go", ContentBase64: "eA=="}}},
		"no change": {Done: true, ChecksOK: true},
		"failed":    {Done: true, Outcome: OutcomeFailed, Report: "요약: 검사 도중 죽음"},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.tick()
			e.jobs.status = st
			e.tick()
			if len(e.repo.opened) != 0 || !strings.Contains(strings.Join(e.repo.labels[5], " "), "+"+LabelStuck) {
				t.Fatalf("opened %v labels %v", e.repo.opened, e.repo.labels[5])
			}
		})
	}
}

func TestUsageLimitPutsTheIssueBackAndStopsTheDay(t *testing.T) {
	e := setup(t)
	e.tick()
	e.jobs.status = Status{Done: true, Outcome: OutcomeLimit}
	e.tick()
	if !e.repo.on[5][LabelReady] || e.repo.on[5][LabelStuck] {
		t.Fatalf("labels: %v", e.repo.labels[5])
	}
	e.now = e.now.Add(time.Hour)
	e.tick()
	if len(e.jobs.started) != 1 {
		t.Fatal("no more runs after the usage limit")
	}
}

func TestBudget(t *testing.T) {
	e := setup(t)
	e.now = time.Date(2026, 12, 14, 9, 0, 0, 0, settle.KST)
	e.tick()
	if len(e.jobs.started) != 0 {
		t.Fatal("outside the hours")
	}
	e.now = time.Date(2026, 12, 14, 6, 0, 0, 0, settle.KST)
	e.gw.SetWrites(false, "t", "emergency")
	e.tick()
	if len(e.jobs.started) != 0 {
		t.Fatal("the write switch stops dev runs")
	}
	e.gw.SetWrites(true, "t", "t")
	for i := 0; i < 5; i++ {
		e.repo.ready(5) // the owner labels it again after each stuck
		e.tick()        // start
		e.jobs.status = Status{Done: true, Outcome: OutcomeFailed}
		e.tick() // end → stuck
		e.jobs.status = Status{}
	}
	if len(e.jobs.started) != 3 {
		t.Fatalf("daily cap 3: %d", len(e.jobs.started))
	}
}

func TestReportlessFailureRetriesOnceThenStuck(t *testing.T) {
	for _, outcome := range []string{OutcomeFailed, OutcomeLost} {
		t.Run(outcome, func(t *testing.T) {
			e := setup(t)
			e.tick()
			e.jobs.status = Status{Done: true, Outcome: outcome}
			e.tick()
			if !e.repo.on[5][LabelReady] || e.repo.on[5][LabelStuck] || len(e.pushes) != 0 {
				t.Fatalf("back to ready: %v", e.repo.labels[5])
			}
			if c := e.repo.comments[5]; len(c) != 1 || !strings.Contains(c[0], "보고 없이 실패 — 한 번 다시") {
				t.Fatalf("comments: %v", c)
			}
			e.jobs.status = Status{}
			e.tick()
			if len(e.jobs.started) != 2 || e.jobs.started[1].Issue != 5 || e.jobs.started[1].Attempt != 1 {
				t.Fatalf("restart: %+v", e.jobs.started)
			}
			e.jobs.status = Status{Done: true, Outcome: outcome}
			e.tick()
			if !e.repo.on[5][LabelStuck] || e.repo.on[5][LabelReady] {
				t.Fatalf("second failure is stuck: %v", e.repo.labels[5])
			}
			if n := e.r.UsedToday(); n != 2 {
				t.Fatalf("retry counts against the cap: %d", n)
			}
		})
	}
}

func TestFailureWithReportIsStuckAtOnce(t *testing.T) {
	e := setup(t)
	e.tick()
	e.jobs.status = Status{Done: true, Outcome: OutcomeFailed, Base: "b"}
	e.tick()
	if !e.repo.on[5][LabelStuck] {
		t.Fatalf("labels: %v", e.repo.labels[5])
	}
}
