package kube

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/runs"
)

func TestAgentJobsStartAndCheck(t *testing.T) {
	var job, secret map[string]any
	condition := `{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}`
	exit := 75
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "POST /apis/batch/v1/namespaces/agents/jobs":
			json.Unmarshal(body, &job)
			io.WriteString(w, `{"metadata":{"uid":"uid-1"}}`)
		case "POST /api/v1/namespaces/agents/secrets":
			json.Unmarshal(body, &secret)
			io.WriteString(w, `{}`)
		case "GET /apis/batch/v1/namespaces/agents/jobs/agent-run-7":
			io.WriteString(w, `{"status":{"conditions":[`+condition+`]}}`)
		case "GET /apis/batch/v1/namespaces/agents/jobs/agent-run-8":
			http.Error(w, `{"reason":"NotFound"}`, 404)
		case "GET /api/v1/namespaces/agents/pods":
			if r.URL.Query().Get("labelSelector") != "job-name=agent-run-7" {
				t.Errorf("selector %q", r.URL.RawQuery)
			}
			w.Write([]byte(`{"items":[{"metadata":{"name":"agent-run-7-x"},"status":{"containerStatuses":[{"state":{"terminated":{"exitCode":` + itoa(exit) + `}}}]}}]}`))
		case "GET /api/v1/namespaces/agents/pods/agent-run-7-x/log":
			io.WriteString(w, "working\nVL_RESULT {\"result\":\"보고서\",\"total_cost_usd\":1.5}\n")
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, 500)
		}
	}))
	defer srv.Close()
	a := &AgentJobs{C: &Client{Base: srv.URL, Token: func() (string, error) { return "t", nil }, HTTP: srv.Client()},
		Namespace: "agents", Image: "ghcr.io/dlddu/venture-loop-agent:abc", GatewayURL: "http://gw", ClaudeSecret: "claude"}

	err := a.Start(context.Background(), runs.Spec{Run: 7, Job: "agent-run-7", Trigger: "schedule", Model: "sonnet", Token: "vl_agent_x", Deadline: 30 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(job)
	for _, want := range []string{`"activeDeadlineSeconds":1800`, `"backoffLimit":0`, `"automountServiceAccountToken":false`,
		`"image":"ghcr.io/dlddu/venture-loop-agent:abc"`, `"readOnlyRootFilesystem":true`, `{"name":"VL_TIMEOUT","value":"1680"}`,
		`"secretKeyRef":{"key":"token","name":"agent-run-7"}`, `"secretKeyRef":{"key":"CLAUDE_CODE_OAUTH_TOKEN","name":"claude"}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("job lacks %s", want)
		}
	}
	if strings.Contains(string(b), "vl_agent_x") {
		t.Error("the token is in the Job spec")
	}
	sb, _ := json.Marshal(secret)
	if !strings.Contains(string(sb), `"uid":"uid-1"`) || !strings.Contains(string(sb), `"token":"vl_agent_x"`) {
		t.Errorf("secret: %s", sb)
	}

	st, err := a.Check(context.Background(), "agent-run-7")
	if err != nil || !st.Done || st.Outcome != runs.OutcomeLimit || st.Result != "보고서" || st.CostUSD != 1.5 {
		t.Fatalf("limit: %+v %v", st, err)
	}
	condition, exit = `{"type":"Failed","status":"True","reason":"DeadlineExceeded"}`, 143
	if st, _ := a.Check(context.Background(), "agent-run-7"); st.Outcome != runs.OutcomeTimeout {
		t.Fatalf("timeout: %+v", st)
	}
	condition, exit = `{"type":"Complete","status":"True"}`, 0
	if st, _ := a.Check(context.Background(), "agent-run-7"); st.Outcome != runs.OutcomeSucceeded {
		t.Fatalf("success: %+v", st)
	}
	condition = `{"type":"Complete","status":"False"}`
	if st, _ := a.Check(context.Background(), "agent-run-7"); st.Done {
		t.Fatalf("running: %+v", st)
	}
	if st, _ := a.Check(context.Background(), "agent-run-8"); !st.Done || st.Outcome != runs.OutcomeLost {
		t.Fatalf("gone: %+v", st)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
