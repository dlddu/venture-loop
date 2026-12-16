// Package report writes the weekly report of the unattended loops as an issue
// in venture-loop: the four numbers per repository and work kind, and which
// grades the numbers would allow to move. It only reports. A grade changes by
// a person's PR to .agent/autonomy.yml (a protected path).
//
//  1. Merged without edits: agent PRs merged with no commit from a person.
//  2. Defects after merge: merged agent PRs reverted within 7 days (dev), and
//     experiment changes the smoke watcher took back.
//  3. Escalations: dev issues that ended agent:stuck, and smoke errors.
//  4. Cost per merged PR: Claude Code's own estimate of the runs (subscription
//     usage, not money), failed runs included.
package report

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// EntryReport is the ledger line of a published report.
const EntryReport = "weekly_report"

// Starting values for moving a grade up (the design's, not a person's yet).
const (
	streakForL1 = 20
	defectLimit = 0.05
)

// PRInfo is a pull request as the report needs it.
type PRInfo struct {
	Merged       bool
	MergedAt     time.Time
	HumanCommits int
}

// GH is the venture-loop repository through the App.
type GH interface {
	PR(ctx context.Context, number int) (PRInfo, error)
	IssueKind(ctx context.Context, number int) (string, error)
	// Reverted lists PRs that a merged revert PR names, among PRs closed since.
	Reverted(ctx context.Context, since time.Time) (map[int]bool, error)
	CreateIssue(ctx context.Context, title, body string, labels []string) (int, error)
}

// Reporter publishes once a week.
type Reporter struct {
	GW  *gateway.Gateway
	GH  GH
	Loc *time.Location
	// Weekday and Hour (local) when the report is due.
	Weekday time.Weekday
	Hour    int
	Now     func() time.Time
}

func (r *Reporter) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

type published struct {
	Week  string `json:"week"`
	Issue int    `json:"issue"`
}

func week(t time.Time) string {
	y, w := t.ISOWeek()
	return fmt.Sprintf("%d-W%02d", y, w)
}

// Tick publishes this week's report when it is due and not yet out.
func (r *Reporter) Tick(ctx context.Context) {
	now := r.now().In(r.Loc)
	if now.Weekday() != r.Weekday || now.Hour() < r.Hour {
		return
	}
	wk := week(now)
	for _, e := range r.GW.EntriesOf(EntryReport) {
		var p published
		if json.Unmarshal(e.Data, &p) == nil && p.Week == wk {
			return
		}
	}
	body, err := r.Build(ctx, now)
	if err != nil {
		slog.Warn("weekly report", "error", err)
		return
	}
	n, err := r.GH.CreateIssue(ctx, "주간 리포트 "+wk, body, []string{"report"})
	if err != nil {
		slog.Warn("weekly report issue", "error", err)
		return
	}
	if _, err := r.GW.Record(EntryReport, published{Week: wk, Issue: n}); err != nil {
		slog.Error("weekly report not recorded", "error", err)
	}
	slog.Info("weekly report", "week", wk, "issue", n)
}

type devEvent struct {
	Op      string    `json:"op"`
	At      time.Time `json:"at"`
	Run     int64     `json:"run"`
	Issue   int       `json:"issue"`
	Attempt int       `json:"attempt"`
	PR      int       `json:"pr"`
	Outcome string    `json:"outcome"`
	CostUSD float64   `json:"cost_usd"`
}

type smokeResult struct {
	PR         int    `json:"pr"`
	Experiment string `json:"experiment"`
	Outcome    string `json:"outcome"`
}

// stuck outcomes of a dev run or a CI round (internal/dev).
var stuckOutcome = map[string]bool{"no_change": true, "checks": true, "failed": true, "timeout": true, "lost": true, "pr_failed": true}

type kindStats struct {
	opened, merged, noEdit, reverted, stuck, issues int
	cost                                            float64
	streak                                          int
}

// Build writes the report for the 7 days before now.
func (r *Reporter) Build(ctx context.Context, now time.Time) (string, error) {
	from := now.Add(-7 * 24 * time.Hour)
	in := func(t time.Time) bool { return !t.Before(from) && t.Before(now) }

	// dev: runs, costs and PRs from the ledger
	type devPR struct {
		pr, issue int
		opened    time.Time
	}
	var prs []devPR
	issueKind := map[int]string{}
	kinds := map[string]*kindStats{}
	stat := func(k string) *kindStats {
		if kinds[k] == nil {
			kinds[k] = &kindStats{}
		}
		return kinds[k]
	}
	kindOf := func(issue int) string {
		if k, ok := issueKind[issue]; ok {
			return k
		}
		k, err := r.GH.IssueKind(ctx, issue)
		if err != nil || k == "" {
			k = "feature"
		}
		issueKind[issue] = k
		return k
	}
	started := map[int]bool{}
	for _, e := range r.GW.EntriesOf("dev_run") {
		var ev devEvent
		if json.Unmarshal(e.Data, &ev) != nil {
			continue
		}
		at := ev.At
		if at.IsZero() {
			at = e.Time
		}
		switch {
		case ev.Op == "start" && in(at) && ev.Attempt <= 1 && !started[ev.Issue]:
			started[ev.Issue] = true
			stat(kindOf(ev.Issue)).issues++
		case ev.Op == "end":
			if in(at) {
				stat(kindOf(ev.Issue)).cost += ev.CostUSD
				if stuckOutcome[ev.Outcome] {
					stat(kindOf(ev.Issue)).stuck++
				}
			}
			if ev.Outcome == "pr" && ev.Attempt <= 1 && ev.PR > 0 {
				prs = append(prs, devPR{pr: ev.PR, issue: ev.Issue, opened: at})
			}
		case ev.Op == "ci" && ev.Outcome == "ci_failed" && ev.Attempt >= 2 && in(at):
			stat(kindOf(ev.Issue)).stuck++
		}
	}
	reverted, err := r.GH.Reverted(ctx, from.Add(-7*24*time.Hour))
	if err != nil {
		return "", fmt.Errorf("reverts: %w", err)
	}
	type merged struct {
		at     time.Time
		noEdit bool
	}
	history := map[string][]merged{}
	for _, p := range prs {
		k := kindOf(p.issue)
		s := stat(k)
		if in(p.opened) {
			s.opened++
		}
		info, err := r.GH.PR(ctx, p.pr)
		if err != nil {
			return "", fmt.Errorf("PR #%d: %w", p.pr, err)
		}
		if !info.Merged {
			continue
		}
		history[k] = append(history[k], merged{info.MergedAt, info.HumanCommits == 0})
		if in(info.MergedAt) {
			s.merged++
			if info.HumanCommits == 0 {
				s.noEdit++
			}
			if reverted[p.pr] {
				s.reverted++
			}
		}
	}
	for k, h := range history {
		sort.Slice(h, func(i, j int) bool { return h[i].at.Before(h[j].at) })
		for i := len(h) - 1; i >= 0 && h[i].noEdit; i-- {
			stat(k).streak++
		}
	}

	// experiments: agent PRs and what the smoke watcher decided
	expPRs := 0
	for _, e := range r.GW.EntriesOf(gateway.EntryActionResult) {
		var res gateway.ActionResult
		if json.Unmarshal(e.Data, &res) == nil && res.OK && res.Action == "experiment.pr" && in(e.Time) {
			expPRs++
		}
	}
	smoke := map[string]int{}
	smokeAll := map[string]int{}
	// PRs registered through smoke_track are rehearsals or a person's PRs, not the operating agent's
	manual := map[int]bool{}
	for _, e := range r.GW.EntriesOf("smoke_track") {
		var t smokeResult
		if json.Unmarshal(e.Data, &t) == nil && t.PR > 0 {
			manual[t.PR] = true
		}
	}
	manualReverts := 0
	for _, e := range r.GW.EntriesOf("smoke_result") {
		var s smokeResult
		if json.Unmarshal(e.Data, &s) != nil {
			continue
		}
		if manual[s.PR] {
			if s.Outcome == "revert" && in(e.Time) {
				manualReverts++
			}
			continue
		}
		smokeAll[s.Outcome]++
		if in(e.Time) {
			smoke[s.Outcome]++
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s ~ %s (KST). 자동 생성: venture-loop 주간 리포트. 등급은 사람이 `.agent/autonomy.yml` PR 로 바꾼다.\n\n",
		from.In(r.Loc).Format("2006-01-02 15:04"), now.In(r.Loc).Format("2006-01-02 15:04"))
	b.WriteString("## venture-loop 개발 에이전트\n\n")
	b.WriteString("| 작업 종류 | 이슈 | PR | 머지 | 무수정 머지 | 7일 내 되돌림 | stuck | 비용(추정 USD) | 연속 무수정 |\n|---|---|---|---|---|---|---|---|---|\n")
	names := make([]string, 0, len(kinds))
	for k := range kinds {
		names = append(names, k)
	}
	sort.Strings(names)
	var candidates []string
	for _, k := range names {
		s := kinds[k]
		perMerged := "-"
		if s.merged > 0 {
			perMerged = fmt.Sprintf("%.2f/머지", s.cost/float64(s.merged))
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %s | %d | %d | %.2f (%s) | %d |\n",
			k, s.issues, s.opened, s.merged, ratio(s.noEdit, s.merged), s.reverted, s.stuck, s.cost, perMerged, s.streak)
		if s.streak >= streakForL1 {
			candidates = append(candidates, fmt.Sprintf("- **%s L0→L1 후보**: 최근 머지 %d건 연속 사람 수정 없음(기준 %d). 지금 등급이 L0 인지 확인하고 PR 로 올린다.", k, s.streak, streakForL1))
		} else {
			candidates = append(candidates, fmt.Sprintf("- %s: L0→L1 까지 연속 무수정 %d/%d.", k, s.streak, streakForL1))
		}
	}
	if len(names) == 0 {
		b.WriteString("| (이번 주 실행 없음) | | | | | | | | |\n")
	}
	b.WriteString("\n## venture-experiments 운영 에이전트 (L2)\n\n")
	fmt.Fprintf(&b, "- 실험 PR: %d건\n", expPRs)
	fmt.Fprintf(&b, "- 배포 확인: 통과 %d, 되돌림 %d, 일시정지 %d, 오류 %d, 건너뜀 %d\n",
		smoke["pass"], smoke["revert"], smoke["pause"], smoke["error"], smoke["skip"])
	shipped := smokeAll["pass"] + smokeAll["revert"] + smokeAll["pause"]
	defects := smokeAll["revert"] + smokeAll["pause"]
	fmt.Fprintf(&b, "- 누적 배포 확인 실패율: %s (기준 %.0f%% 미만)\n", ratio(defects, shipped), defectLimit*100)
	if manualReverts > 0 {
		fmt.Fprintf(&b, "- 리허설·수동 등록: 되돌림 %d (위 숫자와 실패율에서 뺐다)\n", manualReverts)
	}
	if smoke["revert"] > 0 || smoke["pause"] > 0 {
		b.WriteString("- **되돌림·일시정지가 있었다**: 그 실험 변경을 보고, 원인이 반복되면 PLAYBOOK·검사 규칙에 넣는다.\n")
	}
	b.WriteString("\n## 등급 후보\n\n")
	if len(candidates) == 0 {
		b.WriteString("- 데이터 없음.\n")
	}
	for _, c := range candidates {
		b.WriteString(c + "\n")
	}
	b.WriteString("\nL1→L2, L2→L3 은 숫자 외에 홀드아웃 시나리오와 자동 되돌림 리허설이 실제로 있어야 한다. 강등 조건(자동 머지 PR 이 장애·되돌림)에 걸리면 바로 내린다.\n")
	return b.String(), nil
}

func ratio(a, b int) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%d/%d (%.0f%%)", a, b, 100*float64(a)/float64(b))
}

// Loop ticks until ctx ends.
func (r *Reporter) Loop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Tick(ctx)
		}
	}
}
