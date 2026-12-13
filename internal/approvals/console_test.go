package approvals

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/dev"
	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/github"
	"github.com/dlddu/venture-loop/internal/kube"
	"github.com/dlddu/venture-loop/internal/questions"
	"github.com/dlddu/venture-loop/internal/settle"
)

func consoleGET(t *testing.T, srvURL, u string) string {
	req, _ := http.NewRequest(http.MethodGet, srvURL+"/", nil)
	if u != "" {
		req.Header.Set("Remote-User", u)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.Status + "\n" + string(b)
}

func formToken(t *testing.T, body, action string) string {
	m := regexp.MustCompile(`action="` + action + `"[^>]*>\s*<input type="hidden" name="token" value="([0-9a-f]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no form for %s", action)
	}
	return m[1]
}

func TestConsoleShowsStateAndTogglesWrites(t *testing.T) {
	g, _, srv := setup(t)
	g.Handle(gateway.Request{Agent: "ops", Action: "experiment.create", Experiment: "shop", Reason: "새 실험"})

	if s := consoleGET(t, srv.URL, ""); !strings.HasPrefix(s, "401") {
		t.Fatalf("no login: %.40s", s)
	}
	body := consoleGET(t, srv.URL, "owner")
	for _, want := range []string{"쓰기 스위치", "켜짐", "experiment.create", "shop", "새 실험", "정산", "꺼져 있다(AGENT_RUNS)"} {
		if !strings.Contains(body, want) {
			t.Errorf("console lacks %q", want)
		}
	}
	tok := formToken(t, body, "/writes")

	off := url.Values{"token": {tok}, "enabled": {"false"}, "reason": {"점검"}}
	if c := post(t, srv, "owner", "/writes", url.Values{"token": {"bad"}, "enabled": {"false"}, "reason": {"x"}}, ""); c != http.StatusForbidden {
		t.Fatalf("forged: %d", c)
	}
	if c := post(t, srv, "owner", "/writes", off, "https://evil.example"); c != http.StatusForbidden {
		t.Fatalf("cross-site: %d", c)
	}
	if c := post(t, srv, "other", "/writes", off, ""); c != http.StatusForbidden {
		t.Fatalf("token is per user: %d", c)
	}
	if !g.Status().WritesEnabled {
		t.Fatal("switched by a refused form")
	}
	if c := post(t, srv, "owner", "/writes", off, ""); c != http.StatusOK || g.Status().WritesEnabled {
		t.Fatalf("turn off: %d %v", c, g.Status().WritesEnabled)
	}
	// no reason: nothing changes
	on := url.Values{"token": {tok}, "enabled": {"true"}, "reason": {" "}}
	post(t, srv, "owner", "/writes", on, "")
	if g.Status().WritesEnabled {
		t.Fatal("turned on without a reason")
	}
}

func TestConsolePauseGoesThroughTheGateway(t *testing.T) {
	g, _, srv := setup(t)
	body := consoleGET(t, srv.URL, "owner")
	tok := formToken(t, body, "/pause")
	if c := post(t, srv, "owner", "/pause", url.Values{"token": {tok}, "experiment": {"shop"}, "reason": {"오류 급증"}}, ""); c != http.StatusOK {
		t.Fatalf("pause: %d", c)
	}
	reqs := g.RecentRequests(5)
	last := reqs[len(reqs)-1]
	if last.Action != "experiment.pause" || last.Agent != "owner:owner" || last.Experiment != "shop" {
		t.Fatalf("recorded: %+v", last)
	}
}

func TestConsoleListsExperiments(t *testing.T) {
	g, _, _ := setup(t)
	g.RecordPayment(settle.PaymentRecord{WebhookID: "w1", Type: "order.paid", OrderID: "o1", Experiment: "shop", Currency: "usd", NetAmount: 700, TotalAmount: 700})
	src := &ExperimentSource{Domain: "dlddu.dev",
		List: func(context.Context) ([]github.Experiment, error) {
			return []github.Experiment{{Name: "shop", Hypothesis: "후원 1건", Public: true}, {Name: "quiet"}, {Name: "new"}}, nil
		},
		State: func(_ context.Context, n string) (kube.ExperimentState, error) {
			switch n {
			case "shop":
				return kube.ExperimentState{Found: true, Ready: 1, Desired: 1}, nil
			case "quiet":
				return kube.ExperimentState{Found: true, Suspended: true}, nil
			}
			return kube.ExperimentState{}, nil
		}}
	srv := httptest.NewServer(New(g).WithExperiments(src))
	defer srv.Close()
	body := consoleGET(t, srv.URL, "owner")
	for _, want := range []string{"실험 3개", `href="https://shop.dlddu.dev"`, "후원 1건", "떠 있음 1/1", "일시정지", "배포 전", "7.00 USD"} {
		if !strings.Contains(body, want) {
			t.Errorf("console lacks %q", want)
		}
	}
	if strings.Contains(body, "quiet.dlddu.dev") {
		t.Error("a private experiment got a link")
	}
}

func TestConsoleAnswersAQuestion(t *testing.T) {
	g, _, _ := setup(t)
	desk := &questions.Desk{GW: g, Loc: kst}
	srv := httptest.NewServer(New(g).WithQuestions(desk))
	defer srv.Close()
	q, err := desk.AskOwner("run-3", questions.Ask{Title: "파일 전달 방식", Context: "전달 수단이 없다", Why: "속이지 않으려고",
		Options: []questions.Option{{Label: "파일 기능 추가", Detail: "되돌릴 수 있음"}, {Label: "도구형", Detail: "안전"}}, Recommend: 1, Default: 2})
	if err != nil {
		t.Fatal(err)
	}
	body := consoleGET(t, srv.URL, "owner")
	for _, want := range []string{"결정 대기 1건", "파일 전달 방식", "파일 기능 추가", "(추천)", "(기본값)", "속이지 않으려고"} {
		if !strings.Contains(body, want) {
			t.Errorf("console lacks %q", want)
		}
	}
	tok := formToken(t, body, "/questions/"+strconv.FormatInt(q.ID, 10))
	if c := post(t, srv, "owner", "/questions/"+strconv.FormatInt(q.ID, 10), url.Values{"token": {tok}, "choice": {"1"}, "note": {"진행"}}, "https://evil.example"); c != http.StatusForbidden {
		t.Fatalf("cross-site: %d", c)
	}
	if c := post(t, srv, "owner", "/questions/"+strconv.FormatInt(q.ID, 10), url.Values{"token": {tok}, "choice": {"1"}, "note": {"진행"}}, ""); c != http.StatusOK {
		t.Fatalf("answer: %d", c)
	}
	got := desk.All()[0]
	if got.Open() || got.Choice != 1 || got.By != "owner:owner" || got.Note != "진행" {
		t.Fatalf("answer: %+v", got)
	}
	if b := consoleGET(t, srv.URL, "owner"); !strings.Contains(b, "결정 대기 0건") || !strings.Contains(b, "<b>파일 기능 추가</b>") {
		t.Fatal("answered question not shown as answered")
	}
}

type devRepo struct{}

func (devRepo) ReadyIssues(context.Context) ([]dev.Issue, error) {
	return []dev.Issue{{Number: 25, Title: "t", Body: "b", Kind: "feature"}}, nil
}
func (devRepo) Labels(context.Context, int, []string, []string) error { return nil }
func (devRepo) Comment(context.Context, int, string) error            { return nil }
func (devRepo) OpenPR(context.Context, string, string, string, string, []dev.File) (int, string, string, error) {
	return 40, "https://github.com/dlddu/venture-loop/pull/40", "head1", nil
}
func (devRepo) Push(context.Context, string, string, []dev.File) (string, error) { return "h", nil }
func (devRepo) CI(context.Context, string) (dev.CI, error)                       { return dev.CI{}, nil }
func (devRepo) PRState(context.Context, int) (bool, bool, error)                 { return false, false, nil }

type devJobs struct{}

func (devJobs) Start(context.Context, dev.Spec) error { return nil }
func (devJobs) Check(context.Context, string) (dev.Status, error) {
	return dev.Status{Done: true, ChecksOK: true, Report: "ok", Files: []dev.File{{Path: "a.go", ContentBase64: "eA=="}}}, nil
}

func TestConsoleShowsDevRuns(t *testing.T) {
	g, _, _ := setup(t)
	now := time.Date(2026, 12, 14, 6, 10, 0, 0, settle.KST)
	r := &dev.Runner{GW: g, Repo: devRepo{}, Launcher: devJobs{}, Now: func() time.Time { return now },
		Cfg: dev.Config{Loc: settle.KST, Hours: []int{6, 7}, DailyCap: 3, Deadline: time.Minute, Model: "sonnet"}}
	r.Tick(context.Background())
	r.Tick(context.Background())
	if len(r.Runs()) != 1 {
		t.Fatalf("runs: %+v", r.Runs())
	}
	srv := httptest.NewServer(New(g).WithDev(r))
	defer srv.Close()
	body := consoleGET(t, srv.URL, "owner")
	for _, want := range []string{"개발 에이전트", "오늘 1/3회", `issues/25"`, `pull/40"`, "12-14 06:10", "pr"} {
		if !strings.Contains(body, want) {
			t.Errorf("console lacks %q", want)
		}
	}
	if strings.Contains(body, `action="/dev`) {
		t.Error("dev section has a form")
	}
}

func TestConsoleHidesDevWhenOff(t *testing.T) {
	g, _, _ := setup(t)
	var nilRunner *dev.Runner
	srv := httptest.NewServer(New(g).WithDev(nilRunner))
	defer srv.Close()
	if body := consoleGET(t, srv.URL, "owner"); strings.Contains(body, "개발 에이전트") {
		t.Error("dev section drawn without a runner")
	}
}
