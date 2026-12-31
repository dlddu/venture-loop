package approvals

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/github"
)

func TestConsoleListsReviewPRs(t *testing.T) {
	g, _, _ := setup(t)
	src := &ReviewSource{List: func(context.Context) ([]github.ReviewPR, error) {
		return []github.ReviewPR{
			{Number: 41, Title: "첫 PR", Issue: 39, Labels: []string{"risk:low"}, CI: "pass", Created: time.Now().Add(-3*time.Hour - time.Minute)},
			{Number: 42, Title: "둘째", Labels: []string{"risk:human"}, CI: "fail", Created: time.Now().Add(-50 * time.Hour)},
			{Number: 43, Title: "셋째", CI: "pending", Created: time.Now().Add(-5*time.Minute - 30*time.Second)},
		}, nil
	}}
	srv := httptest.NewServer(New(g).WithReviews(src))
	defer srv.Close()
	body := consoleGET(t, srv.URL, "owner")
	for _, want := range []string{"리뷰 대기 PR", "/pull/41", "첫 PR", "/issues/39", "risk:low", "통과", "3시간",
		"risk:human", "실패", "2일", "판정 전", "진행 중", "5분"} {
		if !strings.Contains(body, want) {
			t.Errorf("console lacks %q", want)
		}
	}
}

func TestConsoleNoReviewPRs(t *testing.T) {
	g, _, _ := setup(t)
	srv := httptest.NewServer(New(g).WithReviews(&ReviewSource{List: func(context.Context) ([]github.ReviewPR, error) { return nil, nil }}))
	defer srv.Close()
	if body := consoleGET(t, srv.URL, "owner"); !strings.Contains(body, "리뷰 대기 없음") {
		t.Error("empty line missing")
	}
}

func TestConsoleReviewSourceFails(t *testing.T) {
	g, _, _ := setup(t)
	srv := httptest.NewServer(New(g).WithReviews(&ReviewSource{List: func(context.Context) ([]github.ReviewPR, error) { return nil, errors.New("boom") }}))
	defer srv.Close()
	body := consoleGET(t, srv.URL, "owner")
	if !strings.Contains(body, "GitHub 을 읽지 못했다") || !strings.Contains(body, "최근 요청") {
		t.Error("error line or rest of the page missing")
	}
}

func TestConsoleWithoutReviewSource(t *testing.T) {
	g, _, _ := setup(t)
	srv := httptest.NewServer(New(g).WithReviews(nil))
	defer srv.Close()
	if body := consoleGET(t, srv.URL, "owner"); strings.Contains(body, "리뷰 대기") {
		t.Error("section drawn without a source")
	}
}

func TestReviewSourceCachesForAMinute(t *testing.T) {
	calls := 0
	src := &ReviewSource{List: func(context.Context) ([]github.ReviewPR, error) { calls++; return nil, nil }}
	for i := 0; i < 2; i++ {
		if _, err := src.list(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("calls within a minute: %d", calls)
	}
	src.fetched = time.Now().Add(-2 * time.Minute)
	src.list(context.Background())
	if calls != 2 {
		t.Fatalf("calls after expiry: %d", calls)
	}
}
