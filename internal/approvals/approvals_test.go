package approvals

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/policy"
)

type exec struct{ runs int }

func (e *exec) Amount(req gateway.Request) (int64, error) {
	var p struct {
		Price int64 `json:"price_amount"`
	}
	json.Unmarshal(req.Params, &p)
	return p.Price, nil
}
func (e *exec) Execute(context.Context, int64, gateway.Request) (json.RawMessage, error) {
	e.runs++
	return json.RawMessage(`{}`), nil
}

func setup(t *testing.T) (*gateway.Gateway, *exec, *httptest.Server) {
	t.Helper()
	pol, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	g, _ := gateway.New(pol, l, nil, false)
	g.SetWrites(true, "t", "t")
	ex := &exec{}
	g.Register("product.create", ex)
	srv := httptest.NewServer(New(g))
	t.Cleanup(srv.Close)
	return g, ex, srv
}

func get(t *testing.T, srv *httptest.Server, u string) string {
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/approvals", nil)
	if u != "" {
		req.Header.Set("Remote-User", u)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return strings.TrimSpace(resp.Status + "\n" + string(b))
}

func post(t *testing.T, srv *httptest.Server, u, path string, form url.Values, origin string) int {
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Remote-User", u)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestOverLimitWaitsForTheOwnerPage(t *testing.T) {
	g, ex, srv := setup(t)
	d, _ := g.Handle(gateway.Request{Agent: "ops", Action: "product.create", Experiment: "x", Reason: "launch",
		Params: json.RawMessage(`{"name":"Pricey","price_amount":9900}`)})
	if d.Verdict != gateway.VerdictApproval || ex.runs != 0 {
		t.Fatalf("must wait: %+v", d)
	}
	if p := g.Pending(); len(p) != 1 || p[0].Route != gateway.RouteOwn {
		t.Fatalf("pending: %+v", p)
	}

	if s := get(t, srv, ""); !strings.HasPrefix(s, "401") {
		t.Fatalf("no login: %s", s)
	}
	body := get(t, srv, "owner")
	if !strings.Contains(body, "product.create") || !strings.Contains(body, "9900") {
		t.Fatalf("page: %s", body)
	}
	tok := regexp.MustCompile(`name="token" value="([0-9a-f]+)"`).FindStringSubmatch(body)[1]
	path := "/approvals/" + itoa(d.ID)

	if c := post(t, srv, "owner", path, url.Values{"token": {"bad"}, "decision": {"approve"}}, ""); c != http.StatusForbidden {
		t.Fatalf("forged token: %d", c)
	}
	if c := post(t, srv, "someone-else", path, url.Values{"token": {tok}, "decision": {"approve"}}, ""); c != http.StatusForbidden {
		t.Fatalf("token is per user: %d", c)
	}
	if c := post(t, srv, "owner", path, url.Values{"token": {tok}, "decision": {"approve"}}, "https://evil.example"); c != http.StatusForbidden {
		t.Fatalf("cross-site: %d", c)
	}
	if ex.runs != 0 {
		t.Fatal("nothing ran yet")
	}
	if c := post(t, srv, "owner", path, url.Values{"token": {tok}, "decision": {"approve"}}, ""); c != http.StatusOK || ex.runs != 1 {
		t.Fatalf("approve: %d runs=%d", c, ex.runs)
	}
	if len(g.Pending()) != 0 {
		t.Fatal("no longer pending")
	}
}

func TestPolicyApprovalsDoNotUseTheOwnPage(t *testing.T) {
	g, _, _ := setup(t)
	// experiment.delete is an approval by policy, not by amount
	g.Handle(gateway.Request{Agent: "ops", Action: "experiment.delete", Experiment: "x", Reason: "r"})
	if p := g.Pending(); len(p) != 1 || p[0].Route == gateway.RouteOwn {
		t.Fatalf("pending: %+v", p)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
