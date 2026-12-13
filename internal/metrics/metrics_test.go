package metrics

import (
	"context"
	"io"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/runs"
	"github.com/dlddu/venture-loop/internal/settle"
	"github.com/dlddu/venture-loop/policy"
)

type launcher struct{}

func (launcher) Start(context.Context, runs.Spec) error { return nil }
func (launcher) Check(context.Context, string) (runs.Status, error) {
	return runs.Status{Done: true, Outcome: runs.OutcomeSucceeded, CostUSD: 0.25}, nil
}

func TestMetricsFromTheLedger(t *testing.T) {
	pol, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	g, _ := gateway.New(pol, l, nil, false)
	g.Handle(gateway.Request{Agent: "a", Action: "experiment.create", Experiment: "x", Reason: "r"}) // writes off: deny
	g.SetWrites(true, "t", "t")
	g.Handle(gateway.Request{Agent: "a", Action: "experiment.create", Experiment: "x", Reason: "r"}) // allow, no executor
	g.RecordPayment(settle.PaymentRecord{WebhookID: "w1", Type: "order.paid", OrderID: "o1", Experiment: "x", Currency: "usd", NetAmount: 900, TotalAmount: 900})

	now := time.Now()
	r := &runs.Runner{GW: g, Launcher: launcher{}, Now: func() time.Time { return now },
		Cfg: runs.Config{Loc: settle.KST, DailyCap: 4, Deadline: 30 * time.Minute, Model: "sonnet"}}
	if _, err := r.StartNow(context.Background(), "t"); err != nil {
		t.Fatal(err)
	}
	r.Tick(context.Background())

	srv := httptest.NewServer(Handler(Source{GW: g, Runs: r, Version: "abc",
		Webhooks: func() map[string]int64 { return map[string]int64{"recorded": 1, "bad_signature": 2} }}))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(b)

	for _, want := range []string{
		`venture_loop_build_info{version="abc"} 1`,
		`venture_loop_writes_enabled 1`,
		`venture_loop_requests_total{action="experiment.create",verdict="allow"} 1`,
		`venture_loop_requests_total{action="experiment.create",verdict="deny"} 1`,
		`venture_loop_webhooks_total{result="bad_signature"} 2`,
		`venture_loop_agent_runs_total{outcome="succeeded"} 1`,
		`venture_loop_agent_run_running 0`,
		`venture_loop_agent_runs_today 1`,
		`venture_loop_agent_run_cost_usd_total 0.25`,
		`venture_loop_revenue_minor{experiment="x",currency="usd",window="30d"} 900`,
		`venture_loop_orders{experiment="x",currency="usd",window="today"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	// every family's samples come together, right after its TYPE line
	sample := regexp.MustCompile(`^([a-z_]+)[{ ]`)
	done, cur := map[string]bool{}, ""
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if strings.HasPrefix(line, "# TYPE ") {
			name := strings.Fields(line)[2]
			if done[name] {
				t.Fatalf("family %s declared twice", name)
			}
			done[name], cur = true, name
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		m := sample.FindStringSubmatch(line)
		if m == nil || m[1] != cur {
			t.Fatalf("sample outside its family (%s): %s", cur, line)
		}
	}
}
