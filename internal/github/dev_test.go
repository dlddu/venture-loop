package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReadyIssuesOnlyTheOwners(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const repo = "/repos/dlddu/venture-loop"
		switch r.URL.Path {
		case "/app/installations/42/access_tokens":
			io.WriteString(w, `{"token":"t","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
		case repo + "/issues":
			if r.URL.Query().Get("labels") != "agent:ready" {
				http.Error(w, "labels", 400)
				return
			}
			io.WriteString(w, `[
				{"number":1,"title":"mine","body":"b","user":{"login":"dlddu"},"labels":[{"name":"bug"},{"name":"agent:ready"}]},
				{"number":2,"title":"stranger wrote it","user":{"login":"mallory"},"labels":[]},
				{"number":3,"title":"stranger labeled it","user":{"login":"dlddu"},"labels":[]},
				{"number":4,"title":"a PR","user":{"login":"dlddu"},"pull_request":{},"labels":[]}]`)
		case repo + "/issues/1/events":
			io.WriteString(w, `[{"event":"labeled","actor":{"login":"mallory"},"label":{"name":"agent:ready"}},
				{"event":"labeled","actor":{"login":"dlddu"},"label":{"name":"agent:ready"}}]`)
		case repo + "/issues/3/events":
			io.WriteString(w, `[{"event":"labeled","actor":{"login":"dlddu"},"label":{"name":"agent:ready"}},
				{"event":"labeled","actor":{"login":"mallory"},"label":{"name":"agent:ready"}}]`)
		default:
			http.Error(w, "unexpected "+r.URL.Path, 404)
		}
	}))
	defer srv.Close()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	s := func(v string) func() string { return func() string { return v } }
	app := &App{API: srv.URL, AppID: s("7"), InstallationID: s("42"), PrivateKey: s(pemText), Repo: "dlddu/venture-loop", HTTP: srv.Client()}
	d := &DevRepo{App: app, Owner: "dlddu"}
	got, err := d.ReadyIssues(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Number != 1 || got[0].Kind != "bug" {
		t.Fatalf("%+v", got)
	}
	if _, _, _, err := d.OpenPR(context.Background(), "b", "main", "t", "b", nil); err == nil || !strings.Contains(err.Error(), "agent/") {
		t.Fatalf("only agent/ branches: %v", err)
	}
}
