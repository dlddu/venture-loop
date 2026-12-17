package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dlddu/venture-loop/internal/dev"
	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/smoke"
	"github.com/dlddu/venture-loop/policy"
)

const (
	agentToken = "agent-token-0123456789"
	adminToken = "admin-token-0123456789"
)

func newServer(t *testing.T, cfg Config) (*httptest.Server, *ledger.Ledger) {
	t.Helper()
	p, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	gw, _ := gateway.New(p, l, nil, false)
	srv := httptest.NewServer(New(gw, cfg))
	t.Cleanup(srv.Close)
	return srv, l
}

func post(t *testing.T, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func callAction(t *testing.T, url, action string) map[string]any {
	t.Helper()
	code, out := post(t, url+"/mcp", agentToken,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"request_action","arguments":{"action":"`+action+`","reason":"test","agent":"spoofed"}}}`)
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	res := out["result"].(map[string]any)
	return res["structuredContent"].(map[string]any)
}

func TestNoTokensFailsClosed(t *testing.T) {
	srv, _ := newServer(t, Config{})
	if code, _ := post(t, srv.URL+"/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", code)
	}
}

func TestAdminOffWithoutToken(t *testing.T) {
	srv, _ := newServer(t, Config{})
	if code, _ := post(t, srv.URL+"/admin/writes", "", `{"enabled":true,"reason":"x"}`); code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", code)
	}
}

func TestSwitchThroughHTTP(t *testing.T) {
	srv, l := newServer(t, Config{AgentTokens: map[string]string{agentToken: "builder"}, AdminToken: adminToken})

	if code, _ := post(t, srv.URL+"/mcp", "wrong-token-0123456789", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: want 401, got %d", code)
	}
	code, out := post(t, srv.URL+"/mcp", agentToken, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if code != 200 || out["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize: %d %v", code, out)
	}

	if d := callAction(t, srv.URL, "experiment.pr"); d["verdict"] != "deny" || d["reason"] != "writes_disabled" {
		t.Fatalf("switch off: %v", d)
	}
	if d := callAction(t, srv.URL, "experiment.pause"); d["verdict"] != "allow" {
		t.Fatalf("pause while off: %v", d)
	}
	if code, _ := post(t, srv.URL+"/admin/writes", agentToken, `{"enabled":true,"reason":"x"}`); code != http.StatusUnauthorized {
		t.Fatalf("agent token must not flip the switch, got %d", code)
	}
	if code, _ := post(t, srv.URL+"/admin/writes", adminToken, `{"enabled":true,"by":"test","reason":"x"}`); code != 200 {
		t.Fatalf("enable: %d", code)
	}
	if d := callAction(t, srv.URL, "experiment.pr"); d["verdict"] != "allow" {
		t.Fatalf("switch on: %v", d)
	}
	post(t, srv.URL+"/admin/writes", adminToken, `{"enabled":false,"by":"test","reason":"x"}`)
	if d := callAction(t, srv.URL, "experiment.pr"); d["reason"] != "writes_disabled" {
		t.Fatalf("switch off again: %v", d)
	}

	for _, e := range l.Entries() {
		if e.Type == gateway.EntryActionRequest && !strings.Contains(string(e.Data), `"agent":"builder"`) {
			t.Fatalf("agent must come from the token, got %s", e.Data)
		}
	}
}

type fakeSmoke struct {
	results  []smoke.Result
	trackErr error
	gotPR    int
	gotExp   string
}

func (f *fakeSmoke) Track(pr int, experiment, by, reason string) error {
	f.gotPR, f.gotExp = pr, experiment
	return f.trackErr
}
func (f *fakeSmoke) Results() []smoke.Result { return f.results }

type fakeDev struct{ runs []dev.Run }

func (f *fakeDev) Runs() []dev.Run { return f.runs }

func adminGet(t *testing.T, url, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func TestAdminSmokeOff(t *testing.T) {
	srv, _ := newServer(t, Config{AdminToken: adminToken})
	if code, _ := adminGet(t, srv.URL+"/admin/smoke", adminToken); code != http.StatusServiceUnavailable {
		t.Fatalf("GET want 503, got %d", code)
	}
	if code, _ := post(t, srv.URL+"/admin/smoke", adminToken, `{"pr":1}`); code != http.StatusServiceUnavailable {
		t.Fatalf("POST want 503, got %d", code)
	}
}

func TestAdminSmokeAuth(t *testing.T) {
	srv, _ := newServer(t, Config{AdminToken: adminToken, Smoke: &fakeSmoke{}})
	if code, _ := adminGet(t, srv.URL+"/admin/smoke", ""); code != http.StatusUnauthorized {
		t.Fatalf("GET want 401, got %d", code)
	}
	if code, _ := post(t, srv.URL+"/admin/smoke", "wrong-token-0123456789", `{"pr":1}`); code != http.StatusUnauthorized {
		t.Fatalf("POST want 401, got %d", code)
	}
	// Without ADMIN_TOKEN the endpoint is off entirely.
	off, _ := newServer(t, Config{Smoke: &fakeSmoke{}})
	if code, _ := adminGet(t, off.URL+"/admin/smoke", ""); code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", code)
	}
}

func TestAdminSmokePost(t *testing.T) {
	f := &fakeSmoke{}
	srv, _ := newServer(t, Config{AdminToken: adminToken, Smoke: f})

	if code, _ := post(t, srv.URL+"/admin/smoke", adminToken, `not json`); code != http.StatusBadRequest {
		t.Fatalf("bad body want 400, got %d", code)
	}

	code, out := post(t, srv.URL+"/admin/smoke", adminToken, `{"pr":7,"experiment":"exp-1","by":"me","reason":"x"}`)
	if code != http.StatusAccepted {
		t.Fatalf("want 202, got %d", code)
	}
	if out["tracking"] != float64(7) || out["experiment"] != "exp-1" {
		t.Fatalf("unexpected body %v", out)
	}
	if f.gotPR != 7 || f.gotExp != "exp-1" {
		t.Fatalf("Track got %d %q", f.gotPR, f.gotExp)
	}

	f.trackErr = errors.New("nope")
	if code, _ := post(t, srv.URL+"/admin/smoke", adminToken, `{"pr":8}`); code != http.StatusBadRequest {
		t.Fatalf("Track error want 400, got %d", code)
	}
}

func TestAdminSmokeGet(t *testing.T) {
	f := &fakeSmoke{}
	srv, _ := newServer(t, Config{AdminToken: adminToken, Smoke: f})

	code, body := adminGet(t, srv.URL+"/admin/smoke", adminToken)
	if code != http.StatusOK || body != "[]" {
		t.Fatalf("empty: want 200 [], got %d %q", code, body)
	}

	f.results = []smoke.Result{{}, {}}
	code, body = adminGet(t, srv.URL+"/admin/smoke", adminToken)
	var arr []map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &arr) != nil || len(arr) != 2 {
		t.Fatalf("want 200 with 2 results, got %d %q", code, body)
	}
}

func TestAdminDev(t *testing.T) {
	off, _ := newServer(t, Config{AdminToken: adminToken})
	if code, _ := adminGet(t, off.URL+"/admin/dev", adminToken); code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", code)
	}

	f := &fakeDev{}
	srv, _ := newServer(t, Config{AdminToken: adminToken, Dev: f})
	if code, _ := adminGet(t, srv.URL+"/admin/dev", ""); code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", code)
	}
	code, body := adminGet(t, srv.URL+"/admin/dev", adminToken)
	if code != http.StatusOK || body != "[]" {
		t.Fatalf("empty: want 200 [], got %d %q", code, body)
	}

	f.runs = []dev.Run{{}, {}, {}}
	code, body = adminGet(t, srv.URL+"/admin/dev", adminToken)
	var arr []map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &arr) != nil || len(arr) != 3 {
		t.Fatalf("want 200 with 3 runs, got %d %q", code, body)
	}
}
