package questions

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/settle"
	"github.com/dlddu/venture-loop/policy"
)

func setup(t *testing.T, at time.Time) (*Desk, *[]string, *time.Time) {
	t.Helper()
	pol, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	g, _ := gateway.New(pol, l, nil, false)
	now := at
	var pushes []string
	d := &Desk{GW: g, Loc: settle.KST, ConsoleURL: "https://c", Now: func() time.Time { return now },
		Push: func(title, body string) { pushes = append(pushes, title+"\n"+body) }}
	return d, &pushes, &now
}

func ask(title string) Ask {
	return Ask{Title: title, Context: "구매 후 파일을 줄 방법이 없다", Why: "속이지 않으려면",
		Options:   []Option{{"파일 기능 추가", "게이트웨이 작업, 되돌릴 수 있음"}, {"도구형으로 전환", "매출 낮을 수 있음"}},
		Recommend: 1, Default: 2, Hours: 24}
}

func TestDaytimeQuestionIsPushedAndAnswered(t *testing.T) {
	d, pushes, _ := setup(t, time.Date(2026, 12, 13, 14, 0, 0, 0, settle.KST))
	q, err := d.AskOwner("run-7", ask("파일 전달 방식"))
	if err != nil {
		t.Fatal(err)
	}
	if len(*pushes) != 1 || !strings.Contains((*pushes)[0], "결정 필요 #") || !strings.Contains((*pushes)[0], "1. 파일 기능 추가 (추천)") ||
		!strings.Contains((*pushes)[0], "12-14 14:00 KST 에 2번") || !strings.Contains((*pushes)[0], "https://c") {
		t.Fatalf("push: %v", *pushes)
	}
	if _, err := d.AskOwner("run-7", ask("파일 전달 방식")); err == nil {
		t.Fatal("same question twice")
	}
	if _, err := d.Answer(q.ID, 3, "", "owner:x"); err == nil {
		t.Fatal("choice out of range")
	}
	if _, err := d.Answer(q.ID, 1, "진행해", "owner:x"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Answer(q.ID, 2, "", "owner:x"); err != ErrNotOpen {
		t.Fatalf("answered twice: %v", err)
	}
	got := d.Recent(5)
	if len(got) != 1 || got[0].Open() || got[0].ChoiceLabel() != "파일 기능 추가" || got[0].Note != "진행해" || got[0].By != "owner:x" {
		t.Fatalf("recent: %+v", got)
	}
}

func TestNightQuestionWaitsForMorningAndDefaults(t *testing.T) {
	d, pushes, now := setup(t, time.Date(2026, 12, 13, 2, 30, 0, 0, settle.KST))
	q, err := d.AskOwner("run-2", ask("파일 전달 방식"))
	if err != nil {
		t.Fatal(err)
	}
	d.Tick()
	if len(*pushes) != 0 {
		t.Fatal("pushed at night")
	}
	*now = time.Date(2026, 12, 13, 8, 0, 30, 0, settle.KST)
	d.Tick()
	d.Tick()
	if len(*pushes) != 1 {
		t.Fatalf("morning pushes: %d", len(*pushes))
	}
	*now = q.Deadline.Add(time.Minute)
	d.Tick()
	all := d.All()
	if all[0].Open() || all[0].Choice != 2 || all[0].By != "default" {
		t.Fatalf("default: %+v", all[0])
	}
}

func TestLimitsAndChecks(t *testing.T) {
	d, _, _ := setup(t, time.Date(2026, 12, 13, 14, 0, 0, 0, settle.KST))
	bad := ask("x")
	bad.Options = bad.Options[:1]
	if _, err := d.AskOwner("a", bad); err == nil {
		t.Fatal("one option accepted")
	}
	bad = ask("x")
	bad.Default = 0
	if _, err := d.AskOwner("a", bad); err == nil {
		t.Fatal("no default accepted")
	}
	bad = ask("x")
	bad.Hours = 1
	if _, err := d.AskOwner("a", bad); err == nil {
		t.Fatal("1 hour deadline accepted")
	}
	for i := 0; i < MaxOpen; i++ {
		if _, err := d.AskOwner("a", ask(string(rune('A'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.AskOwner("a", ask("Z")); err == nil || !strings.Contains(err.Error(), "already waiting") {
		t.Fatalf("over the limit: %v", err)
	}
}
