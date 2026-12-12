package runs

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/settle"
	"github.com/dlddu/venture-loop/policy"
)

type fakeLauncher struct {
	started  []Spec
	status   map[string]Status
	startErr error
}

func (f *fakeLauncher) Start(_ context.Context, s Spec) error {
	if f.startErr != nil {
		return f.startErr
	}
	f.started = append(f.started, s)
	return nil
}

func (f *fakeLauncher) Check(_ context.Context, job string) (Status, error) {
	return f.status[job], nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(t *testing.T) (*Runner, *fakeLauncher, *clock, *[]string, *gateway.Gateway, string) {
	t.Helper()
	pol, err := policy.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	g, err := gateway.New(pol, l, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeLauncher{status: map[string]Status{}}
	c := &clock{time.Date(2026, 12, 13, 1, 59, 0, 0, settle.KST)}
	var pushes []string
	r := &Runner{GW: g, Launcher: f, Now: c.now,
		Cfg:  Config{Loc: settle.KST, Hours: []int{2, 3, 4, 5}, DailyCap: 4, Deadline: 30 * time.Minute, Model: "sonnet"},
		Push: func(title, body string) { pushes = append(pushes, title+" | "+body) }}
	return r, f, c, &pushes, g, path
}

func hasAgent(g *gateway.Gateway, name string) bool {
	for _, a := range g.Agents() {
		if a.Name == name {
			return true
		}
	}
	return false
}

func TestScheduleOneRunPerHourWithItsOwnToken(t *testing.T) {
	r, f, c, pushes, g, _ := setup(t)
	ctx := context.Background()

	r.Tick(ctx) // 01:59: not a scheduled hour
	if len(f.started) != 0 {
		t.Fatal("started outside the schedule")
	}
	c.t = c.t.Add(time.Minute) // 02:00
	r.Tick(ctx)
	if len(f.started) != 1 || f.started[0].Job != "agent-run-1" || f.started[0].Model != "sonnet" || f.started[0].Deadline != 30*time.Minute {
		t.Fatalf("started: %+v", f.started)
	}
	tok := f.started[0].Token
	if name, ok := g.AgentFor(tok); !ok || name != "run-1" {
		t.Fatalf("run token: %q %v", name, ok)
	}

	c.t = c.t.Add(10 * time.Minute)
	r.Tick(ctx) // still running: nothing new
	if len(f.started) != 1 || len(*pushes) != 0 {
		t.Fatal("did something while a run was going")
	}

	f.status["agent-run-1"] = Status{Done: true, Outcome: OutcomeSucceeded, Result: "실험 test 를 봤다", CostUSD: 0.42}
	r.Tick(ctx)
	if _, ok := g.AgentFor(tok); ok || hasAgent(g, "run-1") {
		t.Fatal("token still valid after the run")
	}
	if len(*pushes) != 1 || !strings.Contains((*pushes)[0], "#1 끝남") || !strings.Contains((*pushes)[0], "실험 test") {
		t.Fatalf("push: %v", *pushes)
	}
	runs := r.Runs()
	if len(runs) != 1 || runs[0].Outcome != OutcomeSucceeded || runs[0].CostUSD != 0.42 {
		t.Fatalf("runs: %+v", runs)
	}

	c.t = c.t.Add(30 * time.Minute) // 02:41, the 2 o'clock slot is used
	r.Tick(ctx)
	if len(f.started) != 1 {
		t.Fatal("second run in the same hour")
	}
	c.t = time.Date(2026, 12, 13, 3, 0, 30, 0, settle.KST)
	r.Tick(ctx)
	if len(f.started) != 2 || f.started[1].Job != "agent-run-2" {
		t.Fatalf("3 o'clock: %+v", f.started)
	}
}

func TestDailyCapAndUsageLimit(t *testing.T) {
	r, f, c, pushes, _, _ := setup(t)
	ctx := context.Background()
	c.t = time.Date(2026, 12, 13, 12, 0, 0, 0, settle.KST)

	// manual runs count against the same budget
	for i := 1; i <= 4; i++ {
		run, err := r.StartNow(ctx, "test")
		if err != nil {
			t.Fatalf("manual %d: %v", i, err)
		}
		if _, err := r.StartNow(ctx, "test"); err == nil || !strings.Contains(err.Error(), "still going") {
			t.Fatalf("two at once: %v", err)
		}
		f.status[run.Job] = Status{Done: true, Outcome: OutcomeSucceeded}
		r.Tick(ctx)
	}
	if _, err := r.StartNow(ctx, "test"); err == nil || !strings.Contains(err.Error(), "4 runs") {
		t.Fatalf("fifth run: %v", err)
	}

	// next day: a usage limit stops the rest of the day
	c.t = time.Date(2026, 12, 14, 2, 5, 0, 0, settle.KST)
	r.Tick(ctx)
	last := f.started[len(f.started)-1]
	f.status[last.Job] = Status{Done: true, Outcome: OutcomeLimit, ExitCode: 75}
	r.Tick(ctx)
	if !strings.Contains((*pushes)[len(*pushes)-1], "사용량 한도") {
		t.Fatalf("limit push: %v", (*pushes)[len(*pushes)-1])
	}
	n := len(f.started)
	c.t = time.Date(2026, 12, 14, 3, 1, 0, 0, settle.KST)
	r.Tick(ctx)
	r.Tick(ctx) // the skip is recorded once, not every tick
	if len(f.started) != n {
		t.Fatal("ran after the usage limit")
	}
	skips := 0
	for _, run := range r.Runs() {
		if run.Outcome == outcomeSkipped {
			skips++
		}
	}
	if skips != 1 {
		t.Fatalf("skips recorded: %d", skips)
	}
	// skipped hours are not counted, and the day after starts fresh
	c.t = time.Date(2026, 12, 15, 2, 0, 0, 0, settle.KST)
	r.Tick(ctx)
	if len(f.started) != n+1 {
		t.Fatal("did not run the next day")
	}
}

func TestStartFailureUsesNoQuotaAndLeavesNoToken(t *testing.T) {
	r, f, c, pushes, g, _ := setup(t)
	f.startErr = errors.New("forbidden")
	c.t = time.Date(2026, 12, 13, 12, 0, 0, 0, settle.KST)
	if _, err := r.StartNow(context.Background(), "test"); err == nil {
		t.Fatal("no error")
	}
	if hasAgent(g, "run-1") {
		t.Fatal("token left behind")
	}
	if !strings.Contains((*pushes)[0], "시작 못 함") || !strings.Contains((*pushes)[0], "forbidden") {
		t.Fatalf("push: %v", *pushes)
	}
	f.startErr = nil
	for i := 0; i < 4; i++ {
		run, err := r.StartNow(context.Background(), "test")
		if err != nil {
			t.Fatalf("run %d after a failed start: %v", i, err)
		}
		f.status[run.Job] = Status{Done: true, Outcome: OutcomeFailed}
		r.Tick(context.Background())
	}
}

func TestRestartKeepsWatchingTheRun(t *testing.T) {
	r, f, c, _, _, path := setup(t)
	c.t = time.Date(2026, 12, 13, 2, 0, 0, 0, settle.KST)
	r.Tick(context.Background())
	tok := f.started[0].Token

	// a new process replays the same ledger
	pol, _ := policy.Load()
	l2, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	g2, err := gateway.New(pol, l2, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := g2.AgentFor(tok); !ok {
		t.Fatal("run token not replayed")
	}
	r2 := &Runner{GW: g2, Launcher: f, Now: c.now, Cfg: r.Cfg}
	r2.Tick(context.Background()) // still going: no second run
	if len(f.started) != 1 {
		t.Fatal("started a second run beside the first")
	}
	f.status["agent-run-1"] = Status{Done: true, Outcome: OutcomeTimeout}
	r2.Tick(context.Background())
	if _, ok := g2.AgentFor(tok); ok {
		t.Fatal("token not revoked by the new runner")
	}
	if got := r2.Runs()[0].Outcome; got != OutcomeTimeout {
		t.Fatalf("outcome %s", got)
	}
}

func TestParseHours(t *testing.T) {
	h, err := ParseHours("2, 3,4,5")
	if err != nil || len(h) != 4 || h[3] != 5 {
		t.Fatalf("%v %v", h, err)
	}
	if _, err := ParseHours("2,24"); err == nil {
		t.Fatal("24 accepted")
	}
}
