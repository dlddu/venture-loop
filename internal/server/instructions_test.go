package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/instructions"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/policy"
)

// tool calls an MCP tool and returns its structured content and isError.
func tool(t *testing.T, url, name, args string) (map[string]any, bool) {
	t.Helper()
	code, out := post(t, url+"/mcp", "tok-ops-0123456789abcdef", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args))
	res, ok := out["result"].(map[string]any)
	if code != 200 || !ok {
		t.Fatalf("%s: %d %v", name, code, out)
	}
	sc, _ := res["structuredContent"].(map[string]any)
	isErr, _ := res["isError"].(bool)
	return sc, isErr
}

func TestAgentReadsAndReportsAnInstruction(t *testing.T) {
	pol, _ := policy.Load()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "l.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	gw, _ := gateway.New(pol, l, nil, false)
	desk := &instructions.Desk{GW: gw}
	srv := httptest.NewServer(New(gw, Config{AgentTokens: map[string]string{"tok-ops-0123456789abcdef": "run-78"}, Instructions: desk}))
	defer srv.Close()

	if h, _ := tool(t, srv.URL, "history", `{}`); fmt.Sprint(h["instructions"]) != "[]" {
		t.Fatalf("no instructions must be an empty list: %v", h["instructions"])
	}
	i, err := desk.Give("date-calc-kr 가 안 뜬다. 원인을 찾아 고쳐라", "owner:x")
	if err != nil {
		t.Fatal(err)
	}
	h, _ := tool(t, srv.URL, "history", `{}`)
	b, _ := json.Marshal(h["instructions"])
	if !strings.Contains(string(b), "원인을 찾아 고쳐라") || !strings.Contains(string(b), `"state":"open"`) {
		t.Fatalf("history: %s", b)
	}
	if _, isErr := tool(t, srv.URL, "report_instruction", fmt.Sprintf(`{"id":%d,"state":"finished","note":"x"}`, i.ID)); !isErr {
		t.Fatal("unknown state accepted")
	}
	if r, isErr := tool(t, srv.URL, "report_instruction", fmt.Sprintf(`{"id":%d,"state":"done","note":"떴다"}`, i.ID)); isErr || r["open"] != false {
		t.Fatalf("report: %v", r)
	}
	if got := desk.All()[0]; got.Open() || got.Agent != "run-78" || got.Note != "떴다" {
		t.Fatalf("recorded: %+v", got)
	}
	h, _ = tool(t, srv.URL, "history", `{}`)
	if fmt.Sprint(h["instructions"]) != "[]" || !strings.Contains(fmt.Sprint(h["instructions_closed"]), "떴다") {
		t.Fatalf("closed: %v", h)
	}
}
