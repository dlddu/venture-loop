package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/policy"
)

type fakeGitHub struct {
	t          *testing.T
	key        *rsa.PublicKey
	mu         sync.Mutex
	calls      []string
	tree       map[string]any
	tokenReq   map[string]any
	tokenPerms []string
	statuses   map[string]map[string]any
	pulls      map[string]any
	mintings   int
	graphql    string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.URL.Path == "/app/installations/42/access_tokens" {
		// verify the RS256 JWT
		parts := strings.Split(auth, ".")
		if len(parts) != 3 {
			http.Error(w, "bad jwt", 401)
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(f.key, crypto.SHA256, sum[:], sig); err != nil {
			http.Error(w, "bad signature", 401)
			return
		}
		claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
		if !strings.Contains(string(claims), `"iss":"7"`) {
			http.Error(w, "bad iss "+string(claims), 401)
			return
		}
		json.Unmarshal(body, &f.tokenReq)
		pb, _ := json.Marshal(f.tokenReq["permissions"])
		f.tokenPerms = append(f.tokenPerms, string(pb))
		f.mintings++
		io.WriteString(w, `{"token":"ghs_test","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
		return
	}
	if auth != "ghs_test" {
		http.Error(w, "no", 401)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /repos/dlddu/venture-experiments/git/ref/heads/main":
		io.WriteString(w, `{"object":{"sha":"main1"}}`)
	case "GET /repos/dlddu/venture-experiments/git/commits/main1":
		io.WriteString(w, `{"tree":{"sha":"tree1"}}`)
	case "GET /repos/dlddu/venture-experiments/git/trees/tree1":
		if r.URL.Query().Get("recursive") != "1" {
			http.Error(w, "want recursive", 400)
			return
		}
		io.WriteString(w, `{"truncated":false,"tree":[
			{"path":"README.md","type":"blob"},
			{"path":"experiments","type":"tree"},
			{"path":"experiments/test","type":"tree"},
			{"path":"experiments/test/experiment.yaml","type":"blob"},
			{"path":"experiments/test/app/index.html","type":"blob"},
			{"path":"experiments/testing/experiment.yaml","type":"blob"},
			{"path":"experiments/other/experiment.yaml","type":"blob"}]}`)
	case "POST /repos/dlddu/venture-experiments/statuses/commit2":
		var st map[string]any
		json.Unmarshal(body, &st)
		if f.statuses == nil {
			f.statuses = map[string]map[string]any{}
		}
		f.statuses["commit2"] = st
		io.WriteString(w, `{}`)
	case "POST /repos/dlddu/venture-experiments/git/blobs":
		io.WriteString(w, `{"sha":"blob1"}`)
	case "POST /repos/dlddu/venture-experiments/git/trees":
		json.Unmarshal(body, &f.tree)
		io.WriteString(w, `{"sha":"tree2"}`)
	case "POST /repos/dlddu/venture-experiments/git/commits":
		io.WriteString(w, `{"sha":"commit2"}`)
	case "POST /repos/dlddu/venture-experiments/git/refs":
		io.WriteString(w, `{}`)
	case "POST /repos/dlddu/venture-experiments/pulls":
		json.Unmarshal(body, &f.pulls)
		io.WriteString(w, `{"number":5,"html_url":"https://github.com/dlddu/venture-experiments/pull/5","node_id":"PR_x"}`)
	case "POST /graphql":
		f.graphql = string(body)
		io.WriteString(w, `{"data":{"enablePullRequestAutoMerge":{"clientMutationId":null}}}`)
	default:
		http.Error(w, "unexpected", 404)
	}
}

func setup(t *testing.T) (*gateway.Gateway, *fakeGitHub) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	fake := &fakeGitHub{t: t, key: &key.PublicKey}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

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
	if err := g.SetWrites(true, "test", "test"); err != nil {
		t.Fatal(err)
	}
	s := func(v string) func() string { return func() string { return v } }
	app := &App{API: srv.URL, AppID: s("7"), InstallationID: s("42"), PrivateKey: s(pemText),
		Repo: "dlddu/venture-experiments", HTTP: srv.Client()}
	Register(g, app)
	RegisterDelete(g, app)
	return g, fake
}

func TestPROpensUnderTheExperimentOnly(t *testing.T) {
	g, fake := setup(t)
	params := `{"title":"Change the price text","body":"cheaper","files":[
		{"path":"app/index.html","content":"<h1>hi</h1>"},
		{"path":"app/logo.png","content_base64":"iVBORw0KGgo="},
		{"path":"app/old.html","delete":true}]}`
	d, err := g.Handle(gateway.Request{Agent: "builder", Action: ActionPR, Experiment: "test", Reason: "price test", Params: json.RawMessage(params)})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != gateway.OutcomeDone {
		t.Fatalf("pr: %+v", d)
	}
	var res map[string]any
	json.Unmarshal(d.Result, &res)
	if res["number"] != float64(5) || res["auto_merge"] != true || res["branch"] != "venture-loop/test/"+itoa(d.ID) {
		t.Fatalf("result: %v", res)
	}
	entries := fake.tree["tree"].([]any)
	if fake.tree["base_tree"] != "tree1" || len(entries) != 3 {
		t.Fatalf("tree: %v", fake.tree)
	}
	for _, e := range entries {
		m := e.(map[string]any)
		if !strings.HasPrefix(m["path"].(string), "experiments/test/") {
			t.Fatalf("outside the experiment: %v", m)
		}
	}
	if del := entries[2].(map[string]any); del["sha"] != nil || del["path"] != "experiments/test/app/old.html" {
		t.Fatalf("delete entry: %v", del)
	}
	if v, ok := entries[2].(map[string]any)["sha"]; !ok || v != nil {
		t.Fatal("delete must send sha: null")
	}
	if entries[1].(map[string]any)["sha"] != "blob1" {
		t.Fatalf("binary entry: %v", entries[1])
	}
	// the token is narrowed to the one repo
	if b, _ := json.Marshal(fake.tokenReq); string(b) != `{"permissions":{"contents":"write","pull_requests":"write"},"repositories":["venture-experiments"]}` {
		t.Fatalf("token request: %s", b)
	}
	if !strings.Contains(fake.pulls["body"].(string), "price test") || fake.pulls["base"] != "main" {
		t.Fatalf("pull: %v", fake.pulls)
	}
	if !strings.Contains(fake.graphql, "SQUASH") || !strings.Contains(fake.graphql, "PR_x") {
		t.Fatalf("auto-merge: %s", fake.graphql)
	}

	// a second PR reuses the cached installation token
	g.Handle(gateway.Request{Agent: "builder", Action: ActionPR, Experiment: "test", Reason: "again",
		Params: json.RawMessage(`{"title":"t","files":[{"path":"a.txt","content":"x"}],"auto_merge":false}`)})
	if fake.mintings != 1 {
		t.Fatalf("token minted %d times", fake.mintings)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestPRRefusesBadRequestsBeforeCallingGitHub(t *testing.T) {
	g, fake := setup(t)
	bad := map[string]string{
		"no experiment": ``,
		"escape":        `{"title":"t","files":[{"path":"../other/app/x","content":"x"}]}`,
		"absolute":      `{"title":"t","files":[{"path":"/etc/x","content":"x"}]}`,
		"dot git":       `{"title":"t","files":[{"path":"app/.git/config","content":"x"}]}`,
		"unclean":       `{"title":"t","files":[{"path":"app//x","content":"x"}]}`,
		"two kinds":     `{"title":"t","files":[{"path":"x","content":"x","delete":true}]}`,
		"no files":      `{"title":"t","files":[]}`,
		"no title":      `{"files":[{"path":"x","content":"x"}]}`,
		"unknown field": `{"title":"t","files":[{"path":"x","content":"x"}],"base":"deploy"}`,
		"twice":         `{"title":"t","files":[{"path":"x","content":"a"},{"path":"x","content":"b"}]}`,
		"remove":        `{"title":"t","files":[{"path":"experiment.yaml","delete":true}]}`,
	}
	for name, params := range bad {
		exp := "test"
		if name == "no experiment" {
			exp, params = "", `{"title":"t","files":[{"path":"x","content":"x"}]}`
		}
		d, err := g.Handle(gateway.Request{Agent: "builder", Action: ActionPR, Experiment: exp, Reason: "r", Params: json.RawMessage(params)})
		if err == nil && d.Outcome == gateway.OutcomeDone {
			t.Errorf("%s: accepted: %+v", name, d)
		}
	}
	if len(fake.calls) != 0 {
		t.Fatalf("GitHub was called: %v", fake.calls)
	}
}

func TestParseExperimentYAML(t *testing.T) {
	e := parseExperimentYAML("name: freelance-forms\nhypothesis: >-\n  무료 견적서 생성기를 공개하면\n  일부가 후원한다.\npublic: true\n")
	if e.Hypothesis != "무료 견적서 생성기를 공개하면 일부가 후원한다." || !e.Public {
		t.Fatalf("%+v", e)
	}
	if e := parseExperimentYAML("name: x\nhypothesis: \"짧은 가설\"\n"); e.Hypothesis != "짧은 가설" || e.Public {
		t.Fatalf("%+v", e)
	}
}

// countingApprover is an approver with automatic answers: it approves at once.
type countingApprover struct{ asked int }

func (a *countingApprover) Request(ctx context.Context, d gateway.Decision, req gateway.Request) (string, string, error) {
	a.asked++
	return "t1", gateway.ApprovalApproved, nil
}
func (a *countingApprover) Status(ctx context.Context, id string) (string, error) {
	return gateway.ApprovalApproved, nil
}

func TestDeleteWaitsForAPersonThenRemovesTheWholeExperiment(t *testing.T) {
	g, fake := setup(t)
	ap := &countingApprover{}
	g.SetApprover(ap)

	d, err := g.Handle(gateway.Request{Agent: "ops", Action: ActionDelete, Experiment: "test", Reason: "no sales in 3 weeks"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != gateway.OutcomeAwaitingHuman || ap.asked != 0 {
		t.Fatalf("must wait on the own page, not the auto approver: %+v asked=%d", d, ap.asked)
	}
	if p := g.Pending(); len(p) != 1 || p[0].Route != gateway.RouteOwn {
		t.Fatalf("pending: %+v", p)
	}
	g.PollApprovals(context.Background())
	if len(fake.calls) != 0 {
		t.Fatalf("GitHub called before a person approved: %v", fake.calls)
	}

	d, err = g.DecideApproval(d.ID, true, "owner:me", "")
	if err != nil || d.Outcome != gateway.OutcomeDone {
		t.Fatalf("approved: %+v %v", d, err)
	}
	entries := fake.tree["tree"].([]any)
	if len(entries) != 2 {
		t.Fatalf("want the two files of experiments/test only: %v", entries)
	}
	for _, e := range entries {
		m := e.(map[string]any)
		if !strings.HasPrefix(m["path"].(string), "experiments/test/") {
			t.Fatalf("outside the experiment: %v", m)
		}
		if v, ok := m["sha"]; !ok || v != nil {
			t.Fatalf("must delete: %v", m)
		}
	}
	st := fake.statuses["commit2"]
	if st["context"] != ApprovalContext || st["state"] != "success" {
		t.Fatalf("status: %v", st)
	}
	// the status is set before the PR opens
	si, pi := -1, -1
	for i, c := range fake.calls {
		switch c {
		case "POST /repos/dlddu/venture-experiments/statuses/commit2":
			si = i
		case "POST /repos/dlddu/venture-experiments/pulls":
			pi = i
		}
	}
	if si < 0 || pi < 0 || si > pi {
		t.Fatalf("status must come before the PR: %v", fake.calls)
	}
	// ordinary PRs keep a token without statuses; the removal asks for its own
	if len(fake.tokenPerms) != 2 || fake.tokenPerms[1] != `{"contents":"write","pull_requests":"write","statuses":"write"}` {
		t.Fatalf("tokens: %v", fake.tokenPerms)
	}
	var res map[string]any
	json.Unmarshal(d.Result, &res)
	if res["approval_status"] != true || res["auto_merge"] != true || res["branch"] != "venture-loop/test/delete-"+itoa(d.ID) || res["files"] != float64(2) {
		t.Fatalf("result: %v", res)
	}
}

func TestDeleteRefusesBadRequests(t *testing.T) {
	g, fake := setup(t)
	for name, req := range map[string]gateway.Request{
		"no experiment": {Agent: "ops", Action: ActionDelete, Reason: "r"},
		"bad name":      {Agent: "ops", Action: ActionDelete, Experiment: "../x", Reason: "r"},
		"unknown param": {Agent: "ops", Action: ActionDelete, Experiment: "test", Reason: "r", Params: json.RawMessage(`{"branch":"main"}`)},
	} {
		d, _ := g.Handle(req)
		if d.Verdict != gateway.VerdictDeny || d.Reason != gateway.ReasonInvalidParams {
			t.Errorf("%s: %+v", name, d)
		}
	}
	if len(fake.calls) != 0 {
		t.Fatalf("GitHub was called: %v", fake.calls)
	}
}
