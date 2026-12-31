package approvals

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/instructions"
	"github.com/dlddu/venture-loop/internal/runs"
)

type launcher struct{ started int }

func (l *launcher) Start(context.Context, runs.Spec) error { l.started++; return nil }
func (l *launcher) Check(context.Context, string) (runs.Status, error) {
	return runs.Status{}, nil
}

func postBody(t *testing.T, srv *httptest.Server, path string, form url.Values) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Remote-User", "owner")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestConsoleGivesAndCancelsAnInstruction(t *testing.T) {
	g, _, plain := setup(t)
	if strings.Contains(consoleGET(t, plain.URL, "owner"), "에이전트에게 지시") {
		t.Fatal("section shown without a desk")
	}
	desk := &instructions.Desk{GW: g}
	srv := httptest.NewServer(New(g).WithInstructions(desk))
	defer srv.Close()
	body := consoleGET(t, srv.URL, "owner")
	if strings.Contains(body, "지시하고 지금 실행") {
		t.Fatal("run button without a runner")
	}
	form := url.Values{"token": {formToken(t, body, "/instructions")}, "text": {"<b>고쳐라</b>"}, "when": {"next"}}
	if c := post(t, srv, "owner", "/instructions", form, "https://evil.example"); c != http.StatusForbidden {
		t.Fatalf("cross-site: %d", c)
	}
	if c := post(t, srv, "other", "/instructions", form, ""); c != http.StatusForbidden {
		t.Fatalf("token is per user: %d", c)
	}
	if len(desk.All()) != 0 {
		t.Fatal("a refused form was recorded")
	}
	b := postBody(t, srv, "/instructions", form)
	if !strings.Contains(b, "다음 에이전트 실행이 읽는다") || !strings.Contains(b, "&lt;b&gt;고쳐라") || strings.Contains(b, "<b>고쳐라") {
		t.Fatal("instruction not shown, or not escaped")
	}
	i := desk.All()[0]
	if i.By != "owner:owner" || !i.Open() {
		t.Fatalf("recorded: %+v", i)
	}
	// Refused (the same text again): nothing recorded, the text stays in the box.
	if b := postBody(t, srv, "/instructions", form); len(desk.All()) != 1 || !strings.Contains(b, "required>&lt;b&gt;고쳐라") {
		t.Fatal("duplicate recorded, or the draft was lost")
	}
	path := "/instructions/" + strconv.FormatInt(i.ID, 10) + "/cancel"
	if c := post(t, srv, "owner", path, url.Values{"token": {"bad"}}, ""); c != http.StatusForbidden {
		t.Fatalf("forged cancel: %d", c)
	}
	postBody(t, srv, path, form)
	if desk.All()[0].State != instructions.StateCancelled {
		t.Fatal("not cancelled")
	}
}

func TestInstructionStartsARunWithinTheBudget(t *testing.T) {
	g, _, _ := setup(t)
	desk, l := &instructions.Desk{GW: g}, &launcher{}
	runner := &runs.Runner{GW: g, Launcher: l, Cfg: runs.Config{Loc: kst, DailyCap: 1, Deadline: 30 * time.Minute}}
	srv := httptest.NewServer(New(g).WithInstructions(desk).WithRuns(runner))
	defer srv.Close()
	tok := formToken(t, consoleGET(t, srv.URL, "owner"), "/instructions")
	b := postBody(t, srv, "/instructions", url.Values{"token": {tok}, "text": {"date-calc-kr 사이트가 안 뜬다.\n원인을 찾아 고치고, 뜨는 것까지 확인해라."}, "when": {"now"}})
	if l.started != 1 || !strings.Contains(b, "이 시작됐다") {
		t.Fatalf("started %d", l.started)
	}
	b = postBody(t, srv, "/instructions", url.Values{"token": {tok}, "text": {"둘째"}, "when": {"now"}})
	if l.started != 1 || len(desk.All()) != 2 || !strings.Contains(b, "지금 시작하지는 못했다") {
		t.Fatal("over the budget: the instruction must stay and no run may start")
	}
	first := desk.All()[0]
	desk.Report("run-1", first.ID, instructions.StateProgress, "이미지 발행이 실패한 것을 확인했다. PR #11 로 배포를 다시 시도했다.")
	if out := os.Getenv("CONSOLE_HTML"); out != "" {
		os.WriteFile(out, []byte(strings.SplitN(consoleGET(t, srv.URL, "owner"), "\n", 2)[1]), 0o600)
	}
}
