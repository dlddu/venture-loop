package kube

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func rolloutDetail(t *testing.T, deployment string) (bool, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/kustomizations/") {
			io.WriteString(w, `{"status":{"lastAppliedRevision":"main@sha1:abc","conditions":[{"type":"Ready","status":"True"}]}}`)
			return
		}
		io.WriteString(w, `{"items":[`+deployment+`]}`)
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, Token: func() (string, error) { return "t", nil }, HTTP: srv.Client()}
	out, err := c.Rollout(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	return out.RolledOut, out.Detail
}

func TestRolloutDetailMentionsOldPods(t *testing.T) {
	ok, detail := rolloutDetail(t, `{"metadata":{"name":"web","generation":3},"spec":{"replicas":1},"status":{"observedGeneration":3,"replicas":2,"updatedReplicas":1,"availableReplicas":1}}`)
	if ok {
		t.Fatal("old pods still running must not count as rolled out")
	}
	if want := "web updated 1/1 available 1/1, 2 pods (old still running)"; detail != want {
		t.Fatalf("detail = %q, want %q", detail, want)
	}
}

func TestRolloutDetailMentionsStaleGeneration(t *testing.T) {
	ok, detail := rolloutDetail(t, `{"metadata":{"name":"web","generation":4},"spec":{"replicas":1},"status":{"observedGeneration":3,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}`)
	if ok {
		t.Fatal("stale observedGeneration must not count as rolled out")
	}
	if !strings.Contains(detail, "observed generation 3/4") {
		t.Fatalf("detail = %q", detail)
	}
}

func TestRolloutDone(t *testing.T) {
	ok, detail := rolloutDetail(t, `{"metadata":{"name":"web","generation":3},"spec":{"replicas":1},"status":{"observedGeneration":3,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}`)
	if !ok || detail != "" {
		t.Fatalf("ok=%v detail=%q", ok, detail)
	}
}
