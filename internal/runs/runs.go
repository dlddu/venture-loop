// Package runs starts the AI agents on a schedule and keeps them within the
// usage budget a person set: a few runs a day, each with a time limit, one at
// a time.
//
// Each run is a Kubernetes Job (see kube.AgentJobs) running Claude Code with
// the owner's subscription token. The runner gives every run its own gateway
// token and revokes it when the run ends, so an agent can only act through
// the gateway, and only while it runs. Every start and end is a ledger line;
// the budget is counted from the ledger, so a restart does not reset it.
package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// EntryRun is the ledger type for a run starting or ending.
const EntryRun = "agent_run"

// Outcomes of a run.
const (
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
	// OutcomeLimit: the subscription's usage limit was hit. No more runs that day.
	OutcomeLimit   = "usage_limit"
	OutcomeTimeout = "timeout"
	// OutcomeLost: the Job is gone and nobody saw it end.
	OutcomeLost = "lost"
	// OutcomeNotStarted: the Job could not be created.
	OutcomeNotStarted = "not_started"
	// outcomeSkipped: a scheduled hour the budget did not allow.
	outcomeSkipped = "skipped"
)

// Triggers.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
)

// Spec is what the launcher needs to start one run.
type Spec struct {
	Run      int64
	Job      string
	Trigger  string
	Model    string
	Token    string
	Deadline time.Duration
}

// Status is a run's Job as the launcher sees it.
type Status struct {
	Done     bool
	Outcome  string
	ExitCode int
	// Result is the agent's final report, if it printed one.
	Result string
	// CostUSD is what the run would have cost on the API (Claude Code's own
	// estimate); with a subscription it is a gauge of usage, not money spent.
	CostUSD float64
}

// Launcher creates and watches run Jobs.
type Launcher interface {
	Start(ctx context.Context, s Spec) error
	Check(ctx context.Context, job string) (Status, error)
}

// Config is the budget.
type Config struct {
	Loc *time.Location
	// Hours are the local hours a scheduled run starts in (at most one per hour).
	Hours    []int
	DailyCap int
	Deadline time.Duration
	Model    string
}

type event struct {
	Op string `json:"op"` // start | end
	// At is the runner's clock; the budget counts by it.
	At       time.Time `json:"at"`
	Run      int64     `json:"run"`
	Job      string    `json:"job"`
	Trigger  string    `json:"trigger,omitempty"`
	Model    string    `json:"model,omitempty"`
	By       string    `json:"by,omitempty"`
	Outcome  string    `json:"outcome,omitempty"`
	ExitCode int       `json:"exit_code,omitempty"`
	Result   string    `json:"result,omitempty"`
	CostUSD  float64   `json:"cost_usd,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// Run is one run as people and agents see it.
type Run struct {
	Run      int64     `json:"run"`
	Job      string    `json:"job"`
	Trigger  string    `json:"trigger"`
	Model    string    `json:"model"`
	Started  time.Time `json:"started"`
	Ended    time.Time `json:"ended,omitzero"`
	Outcome  string    `json:"outcome,omitempty"`
	Result   string    `json:"result,omitempty"`
	CostUSD  float64   `json:"cost_usd,omitempty"`
	ExitCode int       `json:"exit_code,omitempty"`
}

// Runner keeps the schedule.
type Runner struct {
	GW       *gateway.Gateway
	Launcher Launcher
	Cfg      Config
	// Push sends the owner a notification; nil only logs.
	Push func(title, body string)
	Now  func() time.Time

	mu sync.Mutex // one tick or manual start at a time
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) push(title, body string) {
	slog.Info("agent run", "title", title)
	if r.Push != nil {
		r.Push(title, body)
	}
}

// Runs reads every run from the ledger, oldest first.
func (r *Runner) Runs() []Run {
	byID := map[int64]*Run{}
	var order []int64
	for _, e := range r.GW.EntriesOf(EntryRun) {
		var ev event
		if json.Unmarshal(e.Data, &ev) != nil {
			continue
		}
		switch ev.Op {
		case "start":
			byID[ev.Run] = &Run{Run: ev.Run, Job: ev.Job, Trigger: ev.Trigger, Model: ev.Model, Started: at(ev, e.Time)}
			order = append(order, ev.Run)
		case "end":
			if run := byID[ev.Run]; run != nil {
				run.Ended, run.Outcome, run.Result, run.CostUSD, run.ExitCode = at(ev, e.Time), ev.Outcome, ev.Result, ev.CostUSD, ev.ExitCode
			}
		}
	}
	out := make([]Run, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

func at(ev event, fallback time.Time) time.Time {
	if ev.At.IsZero() {
		return fallback
	}
	return ev.At
}

func (r *Runner) sameDay(a, b time.Time) bool {
	ya, ma, da := a.In(r.Cfg.Loc).Date()
	yb, mb, db := b.In(r.Cfg.Loc).Date()
	return ya == yb && ma == mb && da == db
}

// budget says whether a new run may start now, and why not.
func (r *Runner) budget(runs []Run, now time.Time) error {
	today := 0
	for _, run := range runs {
		if run.Ended.IsZero() {
			return fmt.Errorf("run %d is still going", run.Run)
		}
		if run.Outcome == outcomeSkipped || run.Outcome == OutcomeNotStarted {
			continue // used no quota
		}
		if r.sameDay(run.Started, now) {
			today++
			if run.Outcome == OutcomeLimit {
				return errors.New("the usage limit was hit today; next runs tomorrow")
			}
		}
	}
	if today >= r.Cfg.DailyCap {
		return fmt.Errorf("today's %d runs are used", r.Cfg.DailyCap)
	}
	return nil
}

// UsedToday counts today's runs against the daily budget.
func (r *Runner) UsedToday() int {
	now, n := r.now(), 0
	for _, run := range r.Runs() {
		if run.Outcome == outcomeSkipped || run.Outcome == OutcomeNotStarted {
			continue
		}
		if r.sameDay(run.Started, now) {
			n++
		}
	}
	return n
}

// due says whether a scheduled run should start now: in a scheduled hour that
// has no scheduled run yet today.
func (r *Runner) due(runs []Run, now time.Time) bool {
	local := now.In(r.Cfg.Loc)
	inHour := false
	for _, h := range r.Cfg.Hours {
		if local.Hour() == h {
			inHour = true
		}
	}
	if !inHour {
		return false
	}
	for _, run := range runs {
		s := run.Started.In(r.Cfg.Loc)
		if run.Trigger == TriggerSchedule && r.sameDay(s, local) && s.Hour() == local.Hour() {
			return false
		}
	}
	return true
}

func agentName(run int64) string { return "run-" + strconv.FormatInt(run, 10) }

// Tick checks the running Job, then starts a scheduled run if one is due.
func (r *Runner) Tick(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	runs := r.Runs()
	if len(runs) > 0 && runs[len(runs)-1].Ended.IsZero() {
		r.check(ctx, runs[len(runs)-1])
		return
	}
	now := r.now()
	if !r.due(runs, now) {
		return
	}
	if err := r.budget(runs, now); err != nil {
		slog.Info("scheduled agent run skipped", "why", err.Error())
		// Record the skip as a run that never started so the hour is not retried.
		r.recordSkip(runs, err)
		return
	}
	if _, err := r.start(ctx, runs, TriggerSchedule, "schedule"); err != nil {
		slog.Error("scheduled agent run", "error", err)
	}
}

// recordSkip keeps a skipped hour from being tried every tick. Skips are only
// written once per hour (due() then sees a scheduled run for this hour).
func (r *Runner) recordSkip(runs []Run, why error) {
	id := nextID(runs)
	if _, err := r.GW.Record(EntryRun, event{Op: "start", At: r.now(), Run: id, Trigger: TriggerSchedule, By: "schedule"}); err != nil {
		slog.Error("agent run skip not recorded", "error", err)
		return
	}
	r.GW.Record(EntryRun, event{Op: "end", At: r.now(), Run: id, Outcome: outcomeSkipped, Error: why.Error()})
}

func nextID(runs []Run) int64 {
	var max int64
	for _, run := range runs {
		if run.Run > max {
			max = run.Run
		}
	}
	return max + 1
}

// StartNow starts a run outside the schedule (a person asked). It counts
// against the same daily budget.
func (r *Runner) StartNow(ctx context.Context, by string) (Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	runs := r.Runs()
	if err := r.budget(runs, r.now()); err != nil {
		return Run{}, err
	}
	return r.start(ctx, runs, TriggerManual, by)
}

func (r *Runner) start(ctx context.Context, runs []Run, trigger, by string) (Run, error) {
	id := nextID(runs)
	spec := Spec{Run: id, Job: fmt.Sprintf("agent-run-%d", id), Trigger: trigger, Model: r.Cfg.Model, Deadline: r.Cfg.Deadline}
	// The ledger line comes first: nothing runs that is not recorded.
	_, err := r.GW.Record(EntryRun, event{Op: "start", At: r.now(), Run: id, Job: spec.Job, Trigger: trigger, Model: spec.Model, By: by})
	if err != nil {
		return Run{}, fmt.Errorf("not recorded, not started: %w", err)
	}
	run := Run{Run: id, Job: spec.Job, Trigger: trigger, Model: spec.Model, Started: r.now()}
	fail := func(err error) (Run, error) {
		r.GW.RevokeRunAgent(agentName(id), "run did not start")
		r.end(run, Status{Done: true, Outcome: OutcomeNotStarted}, err)
		return run, err
	}
	spec.Token, err = r.GW.IssueRunAgent(agentName(id), fmt.Sprintf("agent run %d (%s)", id, trigger))
	if err != nil {
		return fail(fmt.Errorf("token: %w", err))
	}
	if err := r.Launcher.Start(ctx, spec); err != nil {
		return fail(fmt.Errorf("job: %w", err))
	}
	slog.Info("agent run started", "run", id, "job", spec.Job, "trigger", trigger)
	return run, nil
}

func (r *Runner) check(ctx context.Context, run Run) {
	st, err := r.Launcher.Check(ctx, run.Job)
	if err != nil {
		slog.Warn("agent run check", "run", run.Run, "error", err)
		// The Job's own deadline ends it; if we cannot see it long after
		// that, stop waiting so the budget does not stall forever.
		if r.now().Sub(run.Started) < r.Cfg.Deadline+time.Hour {
			return
		}
		st = Status{Done: true, Outcome: OutcomeLost}
	}
	if !st.Done {
		return
	}
	if err := r.GW.RevokeRunAgent(agentName(run.Run), "run ended: "+st.Outcome); err != nil {
		slog.Error("run token not revoked", "run", run.Run, "error", err)
		return // try again next tick: never leave a token behind silently
	}
	r.end(run, st, nil)
}

var outcomeTitle = map[string]string{
	OutcomeSucceeded:  "끝남",
	OutcomeFailed:     "실패",
	OutcomeLimit:      "사용량 한도 — 오늘 남은 실행 건너뜀",
	OutcomeTimeout:    "시간 초과",
	OutcomeLost:       "잃어버림(Job 없음)",
	OutcomeNotStarted: "시작 못 함",
}

func (r *Runner) end(run Run, st Status, cause error) {
	ev := event{Op: "end", At: r.now(), Run: run.Run, Job: run.Job, Outcome: st.Outcome, ExitCode: st.ExitCode,
		Result: clip(st.Result, 4000), CostUSD: st.CostUSD}
	if cause != nil {
		ev.Error = cause.Error()
	}
	if _, err := r.GW.Record(EntryRun, ev); err != nil {
		slog.Error("agent run end not recorded", "run", run.Run, "error", err)
	}
	body := st.Result
	if body == "" && cause != nil {
		body = cause.Error()
	}
	if body == "" {
		body = "보고 없음. Job 로그를 확인하세요: " + run.Job
	}
	r.push(fmt.Sprintf("에이전트 실행 #%d %s", run.Run, outcomeTitle[st.Outcome]), clip(body, 1500))
}

func clip(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

// Loop ticks every interval until ctx ends.
func (r *Runner) Loop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		r.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Recent returns the last n finished runs with their reports, newest last.
func (r *Runner) Recent(n int) []Run {
	var done []Run
	for _, run := range r.Runs() {
		if !run.Ended.IsZero() && run.Outcome != outcomeSkipped {
			done = append(done, run)
		}
	}
	sort.SliceStable(done, func(i, j int) bool { return done[i].Run < done[j].Run })
	if len(done) > n {
		done = done[len(done)-n:]
	}
	return done
}

// ParseHours reads "2,3,4,5".
func ParseHours(s string) ([]int, error) {
	var out []int
	for _, part := range splitComma(s) {
		h, err := strconv.Atoi(part)
		if err != nil || h < 0 || h > 23 {
			return nil, fmt.Errorf("hour %q: want 0..23", part)
		}
		out = append(out, h)
	}
	return out, nil
}

func splitComma(s string) []string {
	var out []string
	cur := ""
	for _, c := range s {
		switch c {
		case ',':
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
		case ' ':
		default:
			cur += string(c)
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
