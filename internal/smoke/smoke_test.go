package smoke

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/policy"
)

type fakeExec struct {
	result string
	runs   int
}

func (f *fakeExec) Amount(req gateway.Request) (int64, error) { return 0, nil }
func (f *fakeExec) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	f.runs++
	return json.RawMessage(f.result), nil
}

type fakeRepo struct {
	pr        PR
	deploy    string
	source    string
	contains  bool
	public    bool
	revertErr error
	reverts   int
}

func (f *fakeRepo) PR(ctx context.Context, n int) (PR, error) { return f.pr, nil }
func (f *fakeRepo) Deploy(ctx context.Context) (string, string, error) {
	return f.deploy, f.source, nil
}
func (f *fakeRepo) Contains(ctx context.Context, sha, anc string) (bool, error) {
	return f.contains, nil
}
func (f *fakeRepo) Public(ctx context.Context, e, sha string) (bool, error) { return f.public, nil }
func (f *fakeRepo) Revert(ctx context.Context, e, merge, title, body string) (int, string, error) {
	f.reverts++
	if f.revertErr != nil {
		return 0, "", f.revertErr
	}
	return 99, "https://example/pull/99", nil
}

type fakeCluster struct{ ro Rollout }

func (f *fakeCluster) Rollout(ctx context.Context, e string) (Rollout, error) { return f.ro, nil }

type env struct {
	w      *Watcher
	repo   *fakeRepo
	cl     *fakeCluster
	pause  *fakeExec
	now    time.Time
	pushes []string
	code   int
	err    error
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
	g.Register("experiment.pr", &fakeExec{result: `{"number":7}`})
	e := &env{pause: &fakeExec{result: `{}`}, code: 200}
	g.Register("experiment.pause", e.pause)
	if d, _ := g.Handle(gateway.Request{Agent: "ops", Action: "experiment.pr", Experiment: "shop", Reason: "r"}); d.Outcome != gateway.OutcomeDone {
		t.Fatalf("pr: %+v", d)
	}
	e.now = time.Now()
	e.repo = &fakeRepo{pr: PR{Merged: true, Closed: true, MergeSHA: "m1", MergedAt: e.now}, deploy: "d1", source: "s1", contains: true, public: true}
	e.cl = &fakeCluster{ro: Rollout{AppliedRevision: "deploy@sha1:d1", Ready: true, RolledOut: true}}
	e.w = &Watcher{GW: g, Repo: e.repo, Cluster: e.cl, Domain: "dlddu.dev", Deadline: 20 * time.Minute, Window: 48 * time.Hour,
		Now:   func() time.Time { return e.now },
		Push:  func(t, b string) { e.pushes = append(e.pushes, t) },
		Probe: func(ctx context.Context, url string) (int, error) { return e.code, e.err }}
	return e
}

func (e *env) results() []Result { return e.w.Results() }

func TestLiveChangePasses(t *testing.T) {
	e := setup(t)
	e.w.Tick(context.Background())
	r := e.results()
	if len(r) != 1 || r[0].Outcome != OutcomePass || r[0].PR != 7 || r[0].Experiment != "shop" || r[0].MergeSHA != "m1" {
		t.Fatalf("results: %+v", r)
	}
	if len(e.pushes) != 0 {
		t.Fatalf("a pass is not pushed: %v", e.pushes)
	}
	e.w.Tick(context.Background())
	if len(e.results()) != 1 {
		t.Fatal("a PR is checked to one outcome only")
	}
}

func TestWaitsUntilLiveOrDeadline(t *testing.T) {
	for name, change := range map[string]func(e *env){
		"deploy not built": func(e *env) { e.repo.contains = false },
		"not applied":      func(e *env) { e.cl.ro.AppliedRevision = "deploy@sha1:old" },
		"not ready":        func(e *env) { e.cl.ro.Ready = false },
		"rolling out":      func(e *env) { e.cl.ro.RolledOut = false },
		"paused":           func(e *env) { e.cl.ro.Suspended = true },
		"site answers 502": func(e *env) { e.code = 502 },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			change(e)
			e.now = e.now.Add(10 * time.Minute)
			e.w.Tick(context.Background())
			if len(e.results()) != 0 || e.repo.reverts != 0 {
				t.Fatalf("before the deadline nothing happens: %+v", e.results())
			}
			e.now = e.now.Add(11 * time.Minute)
			e.w.Tick(context.Background())
			r := e.results()
			if len(r) != 1 || r[0].Outcome != OutcomeRevert || r[0].RevertPR != 99 || e.repo.reverts != 1 {
				t.Fatalf("after the deadline it reverts: %+v", r)
			}
			if len(e.pushes) != 1 {
				t.Fatalf("a revert is pushed: %v", e.pushes)
			}
		})
	}
}

func TestUnreachableProbeLeavesItToTheRollout(t *testing.T) {
	e := setup(t)
	e.err = errors.New("dial tcp: no route")
	e.w.Tick(context.Background())
	if r := e.results(); len(r) != 1 || r[0].Outcome != OutcomePass {
		t.Fatalf("results: %+v", r)
	}
}

func TestNotPublicSkipsTheProbe(t *testing.T) {
	e := setup(t)
	e.repo.public = false
	e.code = 503
	e.w.Tick(context.Background())
	if r := e.results(); len(r) != 1 || r[0].Outcome != OutcomePass {
		t.Fatalf("results: %+v", r)
	}
}

func TestNewExperimentIsPausedNotRemoved(t *testing.T) {
	e := setup(t)
	e.cl.ro.RolledOut = false
	e.repo.revertErr = ErrNewExperiment
	e.now = e.now.Add(21 * time.Minute)
	e.w.Tick(context.Background())
	r := e.results()
	if len(r) != 1 || r[0].Outcome != OutcomePause || e.pause.runs != 1 {
		t.Fatalf("results: %+v pause runs %d", r, e.pause.runs)
	}
}

func TestOpenPRWaitsClosedPRIsSkipped(t *testing.T) {
	e := setup(t)
	e.repo.pr = PR{}
	e.now = e.now.Add(time.Hour)
	e.w.Tick(context.Background())
	if len(e.results()) != 0 {
		t.Fatal("an open PR is waited for")
	}
	e.repo.pr = PR{Closed: true}
	e.w.Tick(context.Background())
	if r := e.results(); len(r) != 1 || r[0].Outcome != OutcomeSkip {
		t.Fatalf("results: %+v", r)
	}
}

func TestTrackedPRAndWindow(t *testing.T) {
	e := setup(t)
	if err := e.w.Track(0, "shop", "me", ""); err == nil {
		t.Fatal("pr is required")
	}
	if err := e.w.Track(12, "test", "owner", "rehearsal"); err != nil {
		t.Fatal(err)
	}
	e.w.Tick(context.Background())
	if r := e.results(); len(r) != 2 {
		t.Fatalf("both the agent's PR and the tracked one: %+v", r)
	}
	// results past the window are not followed
	e2 := setup(t)
	e2.now = e2.now.Add(49 * time.Hour)
	e2.w.Tick(context.Background())
	if len(e2.results()) != 0 {
		t.Fatal("old results are left alone")
	}
}
