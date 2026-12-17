package approvals

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/github"
)

// ReviewSource is where the console's list of agent PRs awaiting review comes from.
type ReviewSource struct {
	List func(context.Context) ([]github.ReviewPR, error)

	mu      sync.Mutex
	cached  []github.ReviewPR
	err     error
	fetched time.Time
}

// WithReviews adds the agent PRs awaiting review to the console (nil: no section).
func (h *Handler) WithReviews(s *ReviewSource) *Handler {
	h.reviews = s
	return h
}

// reviewRow is one line of the console's review list.
type reviewRow struct {
	Number, Issue int
	Title         string
	Verdict, CI   string
	Age           string
}

// list caches the GitHub reading (failures too) for a minute.
func (s *ReviewSource) list(ctx context.Context) ([]github.ReviewPR, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fetched.IsZero() && time.Since(s.fetched) < time.Minute {
		return s.cached, s.err
	}
	prs, err := s.List(ctx)
	if err != nil {
		slog.Warn("review list", "error", err)
	}
	s.cached, s.err, s.fetched = prs, err, time.Now()
	return prs, err
}

func (h *Handler) reviewRows(ctx context.Context, now time.Time) ([]reviewRow, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	prs, err := h.reviews.list(ctx)
	if err != nil {
		return nil, err
	}
	var rows []reviewRow
	for _, p := range prs {
		row := reviewRow{Number: p.Number, Issue: p.Issue, Title: p.Title, Verdict: "판정 전", Age: age(now.Sub(p.Created))}
		for _, l := range p.Labels {
			if l == "risk:low" || l == "risk:human" {
				row.Verdict = l
			}
		}
		switch p.CI {
		case "pass":
			row.CI = "통과"
		case "fail":
			row.CI = "실패"
		default:
			row.CI = "진행 중"
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// age renders how long ago something happened: minutes, hours or days.
func age(d time.Duration) string {
	switch {
	case d < time.Hour:
		return strconv.Itoa(max(int(d/time.Minute), 0)) + "분"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "시간"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + "일"
}
