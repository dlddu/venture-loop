// Package github carries out experiment.pr: an agent's change to one
// experiment, opened as a pull request in the experiments repository.
//
// Agents never hold a GitHub credential. They send the files they want changed
// to the gateway; once the policy allows it, this package signs in as the
// venture-loop GitHub App, writes the files under experiments/<experiment>/
// only, opens the PR and turns on auto-merge. The repository's own checks
// (pr-gate, protected-paths) still decide whether it merges, so a change that
// breaks an experiment's rules waits instead of shipping.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// ActionPR is the policy's name for this action.
const ActionPR = "experiment.pr"

// API is GitHub's REST endpoint.
const API = "https://api.github.com"

// App signs in as a GitHub App installation.
type App struct {
	API string
	// Credentials are read on every token refresh, so a rotated key applies
	// without a restart.
	AppID, InstallationID, PrivateKey func() string
	// Repo is owner/name; the installation token is narrowed to it.
	Repo string
	HTTP *http.Client
	Now  func() time.Time

	mu     sync.Mutex
	tokens map[string]cachedToken
}

type cachedToken struct {
	token   string
	expires time.Time
}

// prPerms is what experiment.pr needs. experiment.delete adds commit statuses
// (statusPerms) and asks for its own token, so an App without that permission
// still opens ordinary PRs.
var (
	prPerms     = map[string]string{"contents": "write", "pull_requests": "write"}
	statusPerms = map[string]string{"contents": "write", "pull_requests": "write", "statuses": "write"}
)

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *App) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return http.DefaultClient
}

// Configured reports whether all three credentials are present.
func (a *App) Configured() bool {
	return a != nil && a.AppID != nil && a.InstallationID != nil && a.PrivateKey != nil &&
		a.AppID() != "" && a.InstallationID() != "" && a.PrivateKey() != ""
}

func parseKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("github app key: not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github app key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app key: not RSA")
	}
	return rk, nil
}

// jwt is the App's own short-lived token (RS256), used only to mint an
// installation token.
func (a *App) jwt() (string, error) {
	key, err := parseKey(a.PrivateKey())
	if err != nil {
		return "", err
	}
	now := a.now().Unix()
	enc := base64.RawURLEncoding
	head := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iat": now - 60, "exp": now + 540, "iss": a.AppID()})
	signing := head + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// installationToken returns a token for Repo with the given permissions,
// cached until five minutes before it expires.
func (a *App) installationToken(ctx context.Context, perms map[string]string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key, _ := json.Marshal(perms)
	if c, ok := a.tokens[string(key)]; ok && a.now().Before(c.expires.Add(-5*time.Minute)) {
		return c.token, nil
	}
	if !a.Configured() {
		return "", errors.New("github app is not configured")
	}
	j, err := a.jwt()
	if err != nil {
		return "", err
	}
	_, name, _ := strings.Cut(a.Repo, "/")
	body := map[string]any{"repositories": []string{name}, "permissions": perms}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := a.call(ctx, j, http.MethodPost, "/app/installations/"+a.InstallationID()+"/access_tokens", body, &out); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	if a.tokens == nil {
		a.tokens = map[string]cachedToken{}
	}
	a.tokens[string(key)] = cachedToken{out.Token, out.ExpiresAt}
	return out.Token, nil
}

func (a *App) call(ctx context.Context, bearer, method, p string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	base := a.API
	if base == "" {
		base = API
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+p, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client().Do(req)
	if err != nil {
		return fmt.Errorf("github %s %s: %w", method, p, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("github %s %s: %d %s", method, p, resp.StatusCode, msg)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (a *App) do(ctx context.Context, method, p string, body, out any) error {
	return a.doAs(ctx, prPerms, method, p, body, out)
}

func (a *App) doAs(ctx context.Context, perms map[string]string, method, p string, body, out any) error {
	tok, err := a.installationToken(ctx, perms)
	if err != nil {
		return err
	}
	return a.call(ctx, tok, method, p, body, out)
}

// File is one change: content (UTF-8), content_base64 (binary), or delete.
type File struct {
	Path          string  `json:"path"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 *string `json:"content_base64,omitempty"`
	Delete        bool    `json:"delete,omitempty"`
}

// Params are experiment.pr's params.
type Params struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	Files []File `json:"files"`
	// AutoMerge defaults to true: the PR merges by itself once the checks pass.
	AutoMerge *bool `json:"auto_merge,omitempty"`
}

const (
	maxFiles     = 100
	maxFileBytes = 512 << 10
	maxAllBytes  = 2 << 20
)

var (
	experimentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,29}$`)
	pathChars      = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

func checkPath(p string) error {
	switch {
	case p == "" || len(p) > 200:
		return errors.New("path must be 1..200 characters")
	case !pathChars.MatchString(p):
		return fmt.Errorf("path %q: only letters, digits and . _ / -", p)
	case strings.HasPrefix(p, "/") || path.Clean(p) != p:
		return fmt.Errorf("path %q must be relative and clean (no //, ./ or trailing /)", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." || part == ".git" {
			return fmt.Errorf("path %q: %q is not allowed", p, part)
		}
	}
	return nil
}

func parse(req gateway.Request) (Params, error) {
	var p Params
	if !experimentName.MatchString(req.Experiment) {
		return p, errors.New("experiment is required: lowercase letters, digits and -, at most 30")
	}
	if len(req.Params) == 0 {
		return p, errors.New("params are required: title, files")
	}
	dec := json.NewDecoder(bytes.NewReader(req.Params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	p.Title = strings.TrimSpace(p.Title)
	if p.Title == "" || len(p.Title) > 200 || strings.ContainsAny(p.Title, "\r\n") {
		return p, errors.New("title must be one line of 1..200 characters")
	}
	if len(p.Body) > 20000 {
		return p, errors.New("body is longer than 20000 characters")
	}
	if len(p.Files) == 0 || len(p.Files) > maxFiles {
		return p, fmt.Errorf("files must have 1..%d entries", maxFiles)
	}
	seen, total := map[string]bool{}, 0
	for i, f := range p.Files {
		if err := checkPath(f.Path); err != nil {
			return p, fmt.Errorf("files[%d]: %w", i, err)
		}
		if seen[f.Path] {
			return p, fmt.Errorf("files[%d]: %q appears twice", i, f.Path)
		}
		seen[f.Path] = true
		n := 0
		if f.Content != nil {
			n++
		}
		if f.ContentBase64 != nil {
			n++
		}
		if f.Delete {
			n++
		}
		if n != 1 {
			return p, fmt.Errorf("files[%d]: give exactly one of content, content_base64, delete", i)
		}
		if f.Delete && f.Path == "experiment.yaml" {
			// Without experiment.yaml the platform removes the experiment and its
			// namespace: that is experiment.delete, which a person approves.
			return p, fmt.Errorf("files[%d]: deleting experiment.yaml removes the experiment; request %s instead", i, ActionDelete)
		}
		size := 0
		switch {
		case f.Content != nil:
			size = len(*f.Content)
		case f.ContentBase64 != nil:
			b, err := base64.StdEncoding.DecodeString(*f.ContentBase64)
			if err != nil {
				return p, fmt.Errorf("files[%d]: content_base64: %w", i, err)
			}
			size = len(b)
		}
		if size > maxFileBytes {
			return p, fmt.Errorf("files[%d]: larger than %d bytes", i, maxFileBytes)
		}
		total += size
	}
	if total > maxAllBytes {
		return p, fmt.Errorf("files are larger than %d bytes in all", maxAllBytes)
	}
	return p, nil
}

// PR is the experiment.pr executor.
type PR struct{ App *App }

// Register adds experiment.pr to g.
func Register(g *gateway.Gateway, a *App) { g.Register(ActionPR, PR{a}) }

// Amount implements gateway.Executor: a PR moves no money. It also checks the
// params, so a bad request is refused before anything is recorded as allowed.
func (x PR) Amount(req gateway.Request) (int64, error) {
	_, err := parse(req)
	return 0, err
}

// Execute writes the files on a new branch from main, opens the PR and asks
// for auto-merge (squash, as the ruleset wants linear history).
func (x PR) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	p, err := parse(req)
	if err != nil {
		return nil, err
	}
	a := x.App
	if !a.Configured() {
		return nil, errors.New("github app is not configured")
	}
	repo := "/repos/" + a.Repo
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := a.do(ctx, http.MethodGet, repo+"/git/ref/heads/main", nil, &ref); err != nil {
		return nil, err
	}
	var base struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := a.do(ctx, http.MethodGet, repo+"/git/commits/"+ref.Object.SHA, nil, &base); err != nil {
		return nil, err
	}
	prefix := "experiments/" + req.Experiment + "/"
	entries := make([]map[string]any, 0, len(p.Files))
	for _, f := range p.Files {
		e := map[string]any{"path": prefix + f.Path, "mode": "100644", "type": "blob"}
		switch {
		case f.Delete:
			e["sha"] = nil
		case f.Content != nil:
			e["content"] = *f.Content
		default:
			var blob struct {
				SHA string `json:"sha"`
			}
			if err := a.do(ctx, http.MethodPost, repo+"/git/blobs",
				map[string]string{"content": *f.ContentBase64, "encoding": "base64"}, &blob); err != nil {
				return nil, err
			}
			e["sha"] = blob.SHA
		}
		entries = append(entries, e)
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	if err := a.do(ctx, http.MethodPost, repo+"/git/trees",
		map[string]any{"base_tree": base.Tree.SHA, "tree": entries}, &tree); err != nil {
		return nil, err
	}
	trailer := fmt.Sprintf("Venture-Loop-Request: %d\nVenture-Loop-Agent: %s", id, req.Agent)
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := a.do(ctx, http.MethodPost, repo+"/git/commits", map[string]any{
		"message": p.Title + "\n\n" + trailer, "tree": tree.SHA, "parents": []string{ref.Object.SHA},
	}, &commit); err != nil {
		return nil, err
	}
	branch := "venture-loop/" + req.Experiment + "/" + strconv.FormatInt(id, 10)
	if err := a.do(ctx, http.MethodPost, repo+"/git/refs",
		map[string]string{"ref": "refs/heads/" + branch, "sha": commit.SHA}, nil); err != nil {
		return nil, err
	}
	body := strings.TrimSpace(p.Body)
	if body != "" {
		body += "\n\n"
	}
	body += fmt.Sprintf("---\nventure-loop 게이트웨이 요청 #%d (에이전트 %s, 실험 %s).\n사유: %s", id, req.Agent, req.Experiment, req.Reason)
	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		NodeID  string `json:"node_id"`
	}
	if err := a.do(ctx, http.MethodPost, repo+"/pulls", map[string]any{
		"title": p.Title, "head": branch, "base": "main", "body": body,
	}, &pr); err != nil {
		return nil, fmt.Errorf("%w (branch %s is left behind)", err, branch)
	}
	out := map[string]any{
		"experiment": req.Experiment, "number": pr.Number, "url": pr.HTMLURL,
		"branch": branch, "commit": commit.SHA, "auto_merge": false,
	}
	if p.AutoMerge == nil || *p.AutoMerge {
		if err := a.enableAutoMerge(ctx, pr.NodeID); err != nil {
			out["auto_merge_error"] = err.Error()
		} else {
			out["auto_merge"] = true
		}
	}
	return json.Marshal(out)
}

func (a *App) enableAutoMerge(ctx context.Context, prNode string) error {
	q := map[string]any{
		"query":     `mutation($id: ID!) { enablePullRequestAutoMerge(input: {pullRequestId: $id, mergeMethod: SQUASH}) { clientMutationId } }`,
		"variables": map[string]string{"id": prNode},
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := a.do(ctx, http.MethodPost, "/graphql", q, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return errors.New(out.Errors[0].Message)
	}
	return nil
}

// Experiment is one experiment as its experiment.yaml on main says.
type Experiment struct {
	Name       string
	Hypothesis string
	Public     bool
}

// Experiments lists experiments/*/experiment.yaml on the repository's main.
func (a *App) Experiments(ctx context.Context) ([]Experiment, error) {
	var dirs []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	repo := "/repos/" + a.Repo + "/contents/experiments"
	if err := a.do(ctx, http.MethodGet, repo+"?ref=main", nil, &dirs); err != nil {
		return nil, err
	}
	var out []Experiment
	for _, d := range dirs {
		if d.Type != "dir" || !experimentName.MatchString(d.Name) {
			continue
		}
		var f struct {
			Content string `json:"content"`
		}
		if err := a.do(ctx, http.MethodGet, repo+"/"+d.Name+"/experiment.yaml?ref=main", nil, &f); err != nil {
			out = append(out, Experiment{Name: d.Name})
			continue
		}
		raw, _ := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
		e := parseExperimentYAML(string(raw))
		e.Name = d.Name
		out = append(out, e)
	}
	return out, nil
}

// parseExperimentYAML reads the two keys the console shows. experiment.yaml is
// flat (name, hypothesis, public), with hypothesis often a folded block (>-).
func parseExperimentYAML(s string) Experiment {
	var e Experiment
	lines := strings.Split(s, "\n")
	for i := 0; i < len(lines); i++ {
		key, val, ok := strings.Cut(lines[i], ":")
		if !ok || strings.HasPrefix(key, " ") {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "public":
			e.Public = val == "true"
		case "hypothesis":
			if strings.HasPrefix(val, ">") || strings.HasPrefix(val, "|") {
				var parts []string
				for i+1 < len(lines) && (strings.HasPrefix(lines[i+1], " ") || strings.TrimSpace(lines[i+1]) == "") {
					i++
					if t := strings.TrimSpace(lines[i]); t != "" {
						parts = append(parts, t)
					}
				}
				e.Hypothesis = strings.Join(parts, " ")
			} else {
				e.Hypothesis = strings.Trim(val, `"'`)
			}
		}
	}
	return e
}
