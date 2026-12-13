package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/smoke"
)

// revertGitHub serves the reads Revert and Deploy make, from two trees.
type revertGitHub struct {
	before, now string // JSON tree listings
	tree        map[string]any
	pulls       map[string]any
}

func (f *revertGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	const repo = "/repos/dlddu/venture-experiments"
	switch r.Method + " " + r.URL.Path {
	case "POST /app/installations/42/access_tokens":
		io.WriteString(w, `{"token":"ghs_test","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
	case "GET " + repo + "/git/commits/merge1":
		io.WriteString(w, `{"parents":[{"sha":"parent1"}]}`)
	case "GET " + repo + "/git/commits/parent1":
		io.WriteString(w, `{"tree":{"sha":"tbefore"}}`)
	case "GET " + repo + "/git/ref/heads/main":
		io.WriteString(w, `{"object":{"sha":"main9"}}`)
	case "GET " + repo + "/git/commits/main9":
		io.WriteString(w, `{"tree":{"sha":"tnow"}}`)
	case "GET " + repo + "/git/trees/tbefore":
		io.WriteString(w, f.before)
	case "GET " + repo + "/git/trees/tnow":
		io.WriteString(w, f.now)
	case "POST " + repo + "/git/trees":
		json.Unmarshal(body, &f.tree)
		io.WriteString(w, `{"sha":"t2"}`)
	case "POST " + repo + "/git/commits":
		io.WriteString(w, `{"sha":"c2"}`)
	case "POST " + repo + "/git/refs":
		io.WriteString(w, `{}`)
	case "POST " + repo + "/pulls":
		json.Unmarshal(body, &f.pulls)
		io.WriteString(w, `{"number":31,"html_url":"u","node_id":"PR_r"}`)
	case "POST /graphql":
		io.WriteString(w, `{"data":{}}`)
	case "GET " + repo + "/commits/deploy":
		io.WriteString(w, `{"sha":"dep1","commit":{"message":"deploy: abc\n\nSource-Commit: 0123456789abcdef0123456789abcdef01234567\n"}}`)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, 404)
	}
}

func revertApp(t *testing.T, f *revertGitHub) *App {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := func(v string) func() string { return func() string { return v } }
	return &App{API: srv.URL, AppID: s("7"), InstallationID: s("42"), PrivateKey: s(pemText), Repo: "dlddu/venture-experiments", HTTP: srv.Client()}
}

func TestRevertRestoresTheExperimentOnly(t *testing.T) {
	f := &revertGitHub{
		before: `{"tree":[
			{"path":"experiments/shop/experiment.yaml","type":"blob","mode":"100644","sha":"y1"},
			{"path":"experiments/shop/app/index.html","type":"blob","mode":"100644","sha":"old"},
			{"path":"experiments/shop/app/gone.css","type":"blob","mode":"100644","sha":"g1"},
			{"path":"experiments/other/experiment.yaml","type":"blob","mode":"100644","sha":"o1"}]}`,
		now: `{"tree":[
			{"path":"experiments/shop/experiment.yaml","type":"blob","mode":"100644","sha":"y1"},
			{"path":"experiments/shop/app/index.html","type":"blob","mode":"100644","sha":"new"},
			{"path":"experiments/shop/app/added.js","type":"blob","mode":"100644","sha":"a1"},
			{"path":"experiments/other/experiment.yaml","type":"blob","mode":"100644","sha":"o2"}]}`,
	}
	a := revertApp(t, f)
	n, _, err := a.Revert(context.Background(), "shop", "merge1", "revert shop", "b")
	if err != nil || n != 31 {
		t.Fatalf("revert: %d %v", n, err)
	}
	var got []string
	for _, e := range f.tree["tree"].([]any) {
		m := e.(map[string]any)
		sha, _ := m["sha"].(string)
		if m["sha"] == nil {
			sha = "<delete>"
		}
		got = append(got, m["path"].(string)+"="+sha)
	}
	sort.Strings(got)
	want := "experiments/shop/app/added.js=<delete> experiments/shop/app/gone.css=g1 experiments/shop/app/index.html=old"
	if strings.Join(got, " ") != want {
		t.Fatalf("tree:\n got %v\nwant %s", got, want)
	}
	if f.tree["base_tree"] != "tnow" || f.pulls["base"] != "main" || !strings.HasPrefix(f.pulls["head"].(string), "venture-loop/shop/revert-") {
		t.Fatalf("tree/pull: %v %v", f.tree, f.pulls)
	}
}

func TestRevertOfANewExperimentIsRefused(t *testing.T) {
	f := &revertGitHub{
		before: `{"tree":[{"path":"experiments/other/experiment.yaml","type":"blob","mode":"100644","sha":"o1"}]}`,
		now:    `{"tree":[{"path":"experiments/shop/experiment.yaml","type":"blob","mode":"100644","sha":"y1"}]}`,
	}
	_, _, err := revertApp(t, f).Revert(context.Background(), "shop", "merge1", "t", "b")
	if !errors.Is(err, smoke.ErrNewExperiment) || f.tree != nil {
		t.Fatalf("want ErrNewExperiment and no write: %v %v", err, f.tree)
	}
}

func TestDeployReadsSourceCommit(t *testing.T) {
	d, s, err := revertApp(t, &revertGitHub{}).Deploy(context.Background())
	if err != nil || d != "dep1" || s != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("%s %s %v", d, s, err)
	}
}
