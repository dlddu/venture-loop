package github

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/report"
)

// ReportPR is report.GH.PR: merged or not, and how many commits a person added
// (commits the App made carry its [bot] login).
func (d *DevRepo) ReportPR(ctx context.Context, number int) (report.PRInfo, error) {
	var pr struct {
		Merged   bool       `json:"merged"`
		MergedAt *time.Time `json:"merged_at"`
	}
	n := strconv.Itoa(number)
	if err := d.do(ctx, http.MethodGet, "/pulls/"+n, nil, &pr); err != nil {
		return report.PRInfo{}, err
	}
	var commits []struct {
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	if err := d.do(ctx, http.MethodGet, "/pulls/"+n+"/commits?per_page=100", nil, &commits); err != nil {
		return report.PRInfo{}, err
	}
	out := report.PRInfo{Merged: pr.Merged}
	if pr.MergedAt != nil {
		out.MergedAt = *pr.MergedAt
	}
	for _, c := range commits {
		if c.Author == nil || !strings.HasSuffix(c.Author.Login, "[bot]") {
			out.HumanCommits++
		}
	}
	return out, nil
}

// IssueKind implements report.GH from the issue template's label.
func (d *DevRepo) IssueKind(ctx context.Context, number int) (string, error) {
	var is struct {
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := d.do(ctx, http.MethodGet, "/issues/"+strconv.Itoa(number), nil, &is); err != nil {
		return "", err
	}
	for _, l := range is.Labels {
		switch l.Name {
		case "bug":
			return "bugfix", nil
		case "maintenance":
			return "maintenance", nil
		case "feature":
			return "feature", nil
		}
	}
	return "", nil
}

var revertsRef = regexp.MustCompile(`(?i)\bReverts [\w.-]+/[\w.-]+#(\d+)`)

// Reverted implements report.GH: merged PRs closed since then whose body says
// "Reverts owner/repo#N" (GitHub's revert button writes that).
func (d *DevRepo) Reverted(ctx context.Context, since time.Time) (map[int]bool, error) {
	var list []struct {
		Body     string     `json:"body"`
		MergedAt *time.Time `json:"merged_at"`
		ClosedAt *time.Time `json:"closed_at"`
	}
	if err := d.do(ctx, http.MethodGet, "/pulls?state=closed&sort=updated&direction=desc&per_page=100", nil, &list); err != nil {
		return nil, err
	}
	out := map[int]bool{}
	for _, p := range list {
		if p.MergedAt == nil || p.ClosedAt == nil || p.ClosedAt.Before(since) {
			continue
		}
		for _, m := range revertsRef.FindAllStringSubmatch(p.Body, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil {
				out[n] = true
			}
		}
	}
	return out, nil
}

// CreateIssue implements report.GH.
func (d *DevRepo) CreateIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	var is struct {
		Number int `json:"number"`
	}
	err := d.do(ctx, http.MethodPost, "/issues", map[string]any{"title": title, "body": body, "labels": labels}, &is)
	return is.Number, err
}

// ReportGH adapts DevRepo to report.GH (its PR method name is taken by nothing
// else, but dev.Repo has PRState; keep them apart).
type ReportGH struct{ *DevRepo }

// PR implements report.GH.
func (r ReportGH) PR(ctx context.Context, number int) (report.PRInfo, error) {
	return r.DevRepo.ReportPR(ctx, number)
}
