package kube

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"testing"

	"github.com/dlddu/venture-loop/internal/dev"
)

func TestParseDevLog(t *testing.T) {
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write([]byte(`[{"path":"main.go","content_base64":"eA=="},{"path":"old.go","delete":true}]`))
	w.Close()
	log := "noise\nVL_DEV_FILES " + base64.StdEncoding.EncodeToString(gz.Bytes()) +
		"\nVL_DEV_RESULT {\"result\":\"요약: x\",\"checks_ok\":true,\"base\":\"abc\",\"total_cost_usd\":0.5}\n"
	var st dev.Status
	parseDevLog(log, &st)
	if !st.ChecksOK || st.Base != "abc" || st.Report != "요약: x" || len(st.Files) != 2 || !st.Files[1].Delete {
		t.Fatalf("%+v", st)
	}
	// broken files: never a PR from them
	st = dev.Status{}
	parseDevLog("VL_DEV_FILES !!!\nVL_DEV_RESULT {\"checks_ok\":true}\n", &st)
	if st.ChecksOK || st.Files != nil {
		t.Fatalf("%+v", st)
	}
}

func TestDevJobHasNoGatewayToken(t *testing.T) {
	m := (&DevJobs{Namespace: "a", Image: "i", Repo: "r", ClaudeSecret: "c"}).manifest(dev.Spec{Run: 1, Job: "dev-run-1", Task: "t"})
	c := m["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]map[string]any)[0]
	for _, e := range c["env"].([]map[string]any) {
		if e["name"] == "VL_AGENT_TOKEN" || e["name"] == "VL_GATEWAY_URL" {
			t.Fatalf("dev Job must not get %v", e["name"])
		}
	}
}
