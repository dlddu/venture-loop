// Package smoke checks every experiment change after it ships, and takes it
// back when it does not come up.
//
// An experiment.pr result (or a PR a person asks it to watch) is followed
// until its PR merges. From then on the watcher waits for the change to be
// live: the deploy branch is built from the merge or a later main, the
// experiment's Flux Kustomization has applied that deploy commit, and every
// Deployment in its namespace has rolled out and is available. A public
// experiment must also answer below 500 at https://<name>.<domain>/.
//
// Live in time: the change passes. Not live by the deadline: the watcher opens
// a PR that puts experiments/<name>/ back as it was before the merge, with
// auto-merge (the repository's checks still decide). A brand-new experiment
// has nothing to go back to, and removing one needs a person, so it is paused
// through the gateway instead. Every outcome is a ledger line and a push.
package smoke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// Ledger entry types.
const (
	// EntryTrack asks the watcher to follow a PR it did not open itself.
	EntryTrack = "smoke_track"
	// EntryResult is the outcome for one PR: pass, revert, pause, skip or error.
	EntryResult = "smoke_result"
)

// Outcomes.
const (
	OutcomePass   = "pass"
	OutcomeRevert = "revert"
	OutcomePause  = "pause"
	OutcomeSkip   = "skip"
	OutcomeError  = "error"
)

// ErrNewExperiment is returned by Revert when the experiment did not exist
// before the merge.
var ErrNewExperiment = errors.New("experiment did not exist before this change")

// PR is a pull request as the watcher needs it.
type PR struct {
	Merged   bool
	Closed   bool
	MergeSHA string
	MergedAt time.Time
}

// Repo is the experiments repository (the venture-loop GitHub App).
type Repo interface {
	PR(ctx context.Context, number int) (PR, error)
	// Deploy returns the deploy branch's head and the main commit it was built from.
	Deploy(ctx context.Context) (deploySHA, sourceSHA string, err error)
	// Contains reports whether sha has commit ancestor in its history (or is it).
	Contains(ctx context.Context, sha, ancestor string) (bool, error)
	// Public reads experiment.yaml's public flag at a commit.
	Public(ctx context.Context, experiment, sha string) (bool, error)
	// Revert opens a PR that restores experiments/<name>/ to mergeSHA's parent.
	Revert(ctx context.Context, experiment, mergeSHA, title, body string) (number int, url string, err error)
}

// Rollout is an experiment's state in the cluster.
type Rollout struct {
	// AppliedRevision is the Kustomization's lastAppliedRevision ("deploy@sha1:…").
	AppliedRevision string
	// Ready is the Kustomization's Ready condition.
	Ready bool
	// Suspended: paused, nothing will roll out.
	Suspended bool
	// RolledOut: every Deployment observed its spec, updated and available.
	RolledOut bool
	Detail    string
}

// Cluster reads an experiment's rollout.
type Cluster interface {
	Rollout(ctx context.Context, experiment string) (Rollout, error)
}

// Watcher follows shipped experiment changes.
type Watcher struct {
	GW      *gateway.Gateway
	Repo    Repo
	Cluster Cluster
	// Probe fetches url and returns the HTTP status; nil skips the probe.
	Probe  func(ctx context.Context, url string) (int, error)
	Push   func(title, body string)
	Domain string
	// Deadline after the merge for the change to be live.
	Deadline time.Duration
	// Window: results older than this are not followed (a fresh ledger, a
	// restart after a long outage).
	Window time.Duration
	Now    func() time.Time
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Result is one smoke_result line.
type Result struct {
	PR         int    `json:"pr"`
	Experiment string `json:"experiment"`
	RequestID  int64  `json:"request_id,omitempty"`
	MergeSHA   string `json:"merge_sha,omitempty"`
	Outcome    string `json:"outcome"`
	Detail     string `json:"detail,omitempty"`
	RevertPR   int    `json:"revert_pr,omitempty"`
	RevertURL  string `json:"revert_url,omitempty"`
}

// Track is one smoke_track line.
type Track struct {
	PR         int    `json:"pr"`
	Experiment string `json:"experiment"`
	By         string `json:"by"`
	Reason     string `json:"reason,omitempty"`
}

type candidate struct {
	pr         int
	experiment string
	requestID  int64
	since      time.Time
}

// Track asks the watcher to follow a PR (a person's, or a rehearsal).
func (w *Watcher) Track(pr int, experiment, by, reason string) error {
	if pr <= 0 || experiment == "" || by == "" {
		return errors.New("pr, experiment and by are required")
	}
	_, err := w.GW.Record(EntryTrack, Track{PR: pr, Experiment: experiment, By: by, Reason: reason})
	return err
}

// Results lists the recorded outcomes, oldest first.
func (w *Watcher) Results() []Result {
	var out []Result
	for _, e := range w.GW.EntriesOf(EntryResult) {
		var r Result
		if json.Unmarshal(e.Data, &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

func (w *Watcher) candidates() []candidate {
	done := map[int]bool{}
	for _, r := range w.Results() {
		done[r.PR] = true
	}
	cut := w.now().Add(-w.Window)
	seen := map[int]bool{}
	var out []candidate
	add := func(c candidate) {
		if c.pr <= 0 || done[c.pr] || seen[c.pr] || c.since.Before(cut) {
			return
		}
		seen[c.pr] = true
		out = append(out, c)
	}
	for _, e := range w.GW.EntriesOf(gateway.EntryActionResult) {
		var r gateway.ActionResult
		if json.Unmarshal(e.Data, &r) != nil || !r.OK || r.Action != "experiment.pr" {
			continue
		}
		var res struct {
			Number int `json:"number"`
		}
		json.Unmarshal(r.Result, &res)
		add(candidate{pr: res.Number, experiment: r.Experiment, requestID: r.RequestID, since: e.Time})
	}
	for _, e := range w.GW.EntriesOf(EntryTrack) {
		var t Track
		if json.Unmarshal(e.Data, &t) == nil {
			add(candidate{pr: t.PR, experiment: t.Experiment, since: e.Time})
		}
	}
	return out
}

// Tick looks at every followed PR once.
func (w *Watcher) Tick(ctx context.Context) {
	for _, c := range w.candidates() {
		r, final := w.check(ctx, c)
		if !final {
			continue
		}
		if _, err := w.GW.Record(EntryResult, r); err != nil {
			slog.Error("smoke result not recorded", "pr", c.pr, "error", err)
			continue
		}
		slog.Info("smoke", "pr", r.PR, "experiment", r.Experiment, "outcome", r.Outcome, "detail", r.Detail)
		if w.Push != nil && r.Outcome != OutcomePass && r.Outcome != OutcomeSkip {
			w.Push(pushTitle(r), r.Detail)
		}
	}
}

func pushTitle(r Result) string {
	switch r.Outcome {
	case OutcomeRevert:
		return fmt.Sprintf("실험 %s 배포 실패 → 되돌림 PR #%d", r.Experiment, r.RevertPR)
	case OutcomePause:
		return fmt.Sprintf("실험 %s 배포 실패 → 일시정지", r.Experiment)
	}
	return fmt.Sprintf("실험 %s 배포 확인 실패 (PR #%d) — 사람이 봐야 한다", r.Experiment, r.PR)
}

// Loop ticks until ctx ends.
func (w *Watcher) Loop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Tick(ctx)
		}
	}
}

// check returns the outcome when there is one (final), or false to look again.
func (w *Watcher) check(ctx context.Context, c candidate) (Result, bool) {
	r := Result{PR: c.pr, Experiment: c.experiment, RequestID: c.requestID}
	pr, err := w.Repo.PR(ctx, c.pr)
	if err != nil {
		slog.Warn("smoke: pr", "pr", c.pr, "error", err)
		return r, false
	}
	if !pr.Merged {
		if pr.Closed {
			r.Outcome, r.Detail = OutcomeSkip, "closed without merging"
			return r, true
		}
		return r, false
	}
	r.MergeSHA = pr.MergeSHA
	live, why := w.live(ctx, c.experiment, pr.MergeSHA)
	if live {
		r.Outcome, r.Detail = OutcomePass, why
		return r, true
	}
	if w.now().Sub(pr.MergedAt) < w.Deadline {
		return r, false
	}
	return w.takeBack(ctx, r, why), true
}

// live reports whether the merge is running, and if not, what is missing.
func (w *Watcher) live(ctx context.Context, experiment, merge string) (bool, string) {
	deploy, source, err := w.Repo.Deploy(ctx)
	if err != nil {
		return false, "deploy branch: " + err.Error()
	}
	ok, err := w.Repo.Contains(ctx, source, merge)
	if err != nil {
		return false, "deploy branch: " + err.Error()
	}
	if !ok {
		return false, "deploy branch is not built from this merge yet"
	}
	ro, err := w.Cluster.Rollout(ctx, experiment)
	if err != nil {
		return false, "cluster: " + err.Error()
	}
	if ro.Suspended {
		return false, "paused (Flux suspended)"
	}
	if !strings.Contains(ro.AppliedRevision, deploy) {
		return false, "Flux has not applied deploy " + short(deploy) + " (applied: " + ro.AppliedRevision + ")"
	}
	if !ro.Ready {
		return false, "Kustomization not Ready: " + ro.Detail
	}
	if !ro.RolledOut {
		return false, "rollout not complete: " + ro.Detail
	}
	public, err := w.Repo.Public(ctx, experiment, merge)
	if err != nil {
		return false, "experiment.yaml: " + err.Error()
	}
	if public && w.Probe != nil && w.Domain != "" {
		url := "https://" + experiment + "." + w.Domain + "/"
		code, err := w.Probe(ctx, url)
		switch {
		case err != nil:
			// The cluster may not reach its own public address: the rollout
			// already proved the pods are up, so a network error is not a failure.
			slog.Warn("smoke: probe unreachable, rollout decides", "url", url, "error", err)
		case code >= 500:
			return false, url + " → " + strconv.Itoa(code)
		}
	}
	return true, "deploy " + short(deploy) + " applied, rolled out"
}

func (w *Watcher) takeBack(ctx context.Context, r Result, why string) Result {
	r.Detail = fmt.Sprintf("PR #%d 머지 후 %s 안에 뜨지 않음: %s", r.PR, w.Deadline, why)
	title := fmt.Sprintf("revert %s: PR #%d did not come up", r.Experiment, r.PR)
	body := fmt.Sprintf("venture-loop 배포 확인: PR #%d (머지 %s) 이 %s 안에 뜨지 않아 `experiments/%s/` 를 머지 전으로 되돌린다.\n\n마지막 확인: %s",
		r.PR, short(r.MergeSHA), w.Deadline, r.Experiment, why)
	n, url, err := w.Repo.Revert(ctx, r.Experiment, r.MergeSHA, title, body)
	switch {
	case errors.Is(err, ErrNewExperiment):
		d, perr := w.GW.Handle(gateway.Request{Agent: "smoke", Action: "experiment.pause", Experiment: r.Experiment,
			Reason: "새 실험이 배포 후 뜨지 않음 (PR #" + strconv.Itoa(r.PR) + "): 되돌릴 이전 상태가 없어 멈춘다"})
		if perr != nil || d.Outcome != gateway.OutcomeDone {
			r.Outcome = OutcomeError
			r.Detail += fmt.Sprintf(" / 일시정지 실패: %v %s %s", perr, d.Outcome, d.Detail)
			return r
		}
		r.Outcome = OutcomePause
		r.Detail += " / 새 실험이라 일시정지(제거는 사람이 experiment.delete 로)"
	case err != nil && n > 0:
		// The PR is open; only auto-merge failed. A person merges it.
		r.Outcome, r.RevertPR, r.RevertURL = OutcomeRevert, n, url
		r.Detail += " / " + err.Error()
	case err != nil:
		r.Outcome = OutcomeError
		r.Detail += " / 되돌림 실패: " + err.Error()
	default:
		r.Outcome, r.RevertPR, r.RevertURL = OutcomeRevert, n, url
	}
	return r
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
