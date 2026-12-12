package kube

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/policy"
)

func TestPauseSuspendsThenScales(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+strings.TrimSpace(string(body)))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer sa-token" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			io.WriteString(w, `{"items":[{"metadata":{"name":"web"}},{"metadata":{"name":"worker"}}]}`)
			return
		}
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	pol, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	g, _ := gateway.New(pol, l, nil, false)
	Register(g, &Client{Base: srv.URL, Token: func() (string, error) { return "sa-token", nil }, HTTP: srv.Client()})

	// safety action: allowed even with the write switch off
	d, err := g.Handle(gateway.Request{Agent: "ops", Action: ActionPause, Experiment: "test", Reason: "error spike"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != gateway.OutcomeDone {
		t.Fatalf("pause: %+v", d)
	}
	want := []string{
		`PATCH /apis/kustomize.toolkit.fluxcd.io/v1/namespaces/venture-experiments/kustomizations/exp-test {"spec":{"suspend":true}}`,
		`GET /apis/apps/v1/namespaces/exp-test/deployments `,
		`PATCH /apis/apps/v1/namespaces/exp-test/deployments/web/scale {"spec":{"replicas":0}}`,
		`PATCH /apis/apps/v1/namespaces/exp-test/deployments/worker/scale {"spec":{"replicas":0}}`,
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(calls, "\n"))
	}
	var res map[string]any
	json.Unmarshal(d.Result, &res)
	if res["flux_suspended"] != true {
		t.Fatalf("result: %s", d.Result)
	}

	if d, _ := g.Handle(gateway.Request{Agent: "ops", Action: ActionPause, Experiment: "../kube-system", Reason: "x"}); d.Reason != gateway.ReasonInvalidParams {
		t.Fatalf("bad name must be refused: %+v", d)
	}
}
