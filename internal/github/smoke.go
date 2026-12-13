package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/smoke"
)

// What the smoke watcher (internal/smoke) reads and writes in the experiments
// repository, with the same narrowed token as experiment.pr.

// PR implements smoke.Repo.
func (a *App) PR(ctx context.Context, number int) (smoke.PR, error) {
	var pr struct {
		State          string     `json:"state"`
		Merged         bool       `json:"merged"`
		MergeCommitSHA string     `json:"merge_commit_sha"`
		MergedAt       *time.Time `json:"merged_at"`
	}
	if err := a.do(ctx, http.MethodGet, "/repos/"+a.Repo+"/pulls/"+strconv.Itoa(number), nil, &pr); err != nil {
		return smoke.PR{}, err
	}
	out := smoke.PR{Merged: pr.Merged, Closed: pr.State == "closed", MergeSHA: pr.MergeCommitSHA}
	if pr.MergedAt != nil {
		out.MergedAt = *pr.MergedAt
	}
	return out, nil
}

var sourceCommit = regexp.MustCompile(`(?m)^Source-Commit: ([0-9a-f]{40})\s*$`)

// Deploy implements smoke.Repo: the deploy branch's head and its Source-Commit.
func (a *App) Deploy(ctx context.Context) (string, string, error) {
	var c struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err := a.do(ctx, http.MethodGet, "/repos/"+a.Repo+"/commits/deploy", nil, &c); err != nil {
		return "", "", err
	}
	m := sourceCommit.FindStringSubmatch(c.Commit.Message)
	if m == nil {
		return "", "", fmt.Errorf("deploy %s has no Source-Commit", c.SHA)
	}
	return c.SHA, m[1], nil
}

// Contains implements smoke.Repo.
func (a *App) Contains(ctx context.Context, sha, ancestor string) (bool, error) {
	if sha == ancestor {
		return true, nil
	}
	var cmp struct {
		Status string `json:"status"`
	}
	if err := a.do(ctx, http.MethodGet, "/repos/"+a.Repo+"/compare/"+ancestor+"..."+sha, nil, &cmp); err != nil {
		return false, err
	}
	return cmp.Status == "ahead" || cmp.Status == "identical", nil
}

// Public implements smoke.Repo.
func (a *App) Public(ctx context.Context, experiment, sha string) (bool, error) {
	if !experimentName.MatchString(experiment) {
		return false, errors.New("bad experiment name")
	}
	var f struct {
		Content string `json:"content"`
	}
	if err := a.do(ctx, http.MethodGet, "/repos/"+a.Repo+"/contents/experiments/"+experiment+"/experiment.yaml?ref="+sha, nil, &f); err != nil {
		return false, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
	if err != nil {
		return false, err
	}
	return parseExperimentYAML(string(raw)).Public, nil
}

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

func (a *App) blobsUnder(ctx context.Context, treeSHA, prefix string) (map[string]treeEntry, error) {
	var t struct {
		Tree      []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	if err := a.do(ctx, http.MethodGet, "/repos/"+a.Repo+"/git/trees/"+treeSHA+"?recursive=1", nil, &t); err != nil {
		return nil, err
	}
	if t.Truncated {
		return nil, errors.New("repository tree is too large to list in one call")
	}
	out := map[string]treeEntry{}
	for _, e := range t.Tree {
		if e.Type == "blob" && strings.HasPrefix(e.Path, prefix) {
			out[e.Path] = e
		}
	}
	return out, nil
}

// Revert implements smoke.Repo: on a new branch from main, experiments/<name>/
// becomes what it was in the merge's first parent, and the PR merges by
// itself once the repository's checks pass.
func (a *App) Revert(ctx context.Context, experiment, mergeSHA, title, body string) (int, string, error) {
	if !experimentName.MatchString(experiment) {
		return 0, "", errors.New("bad experiment name")
	}
	repo := "/repos/" + a.Repo
	var merge struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := a.do(ctx, http.MethodGet, repo+"/git/commits/"+mergeSHA, nil, &merge); err != nil {
		return 0, "", err
	}
	if len(merge.Parents) == 0 {
		return 0, "", errors.New("merge commit has no parent")
	}
	var parent, head struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := a.do(ctx, http.MethodGet, repo+"/git/commits/"+merge.Parents[0].SHA, nil, &parent); err != nil {
		return 0, "", err
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := a.do(ctx, http.MethodGet, repo+"/git/ref/heads/main", nil, &ref); err != nil {
		return 0, "", err
	}
	if err := a.do(ctx, http.MethodGet, repo+"/git/commits/"+ref.Object.SHA, nil, &head); err != nil {
		return 0, "", err
	}
	prefix := "experiments/" + experiment + "/"
	before, err := a.blobsUnder(ctx, parent.Tree.SHA, prefix)
	if err != nil {
		return 0, "", err
	}
	if _, ok := before[prefix+"experiment.yaml"]; !ok {
		return 0, "", smoke.ErrNewExperiment
	}
	now, err := a.blobsUnder(ctx, head.Tree.SHA, prefix)
	if err != nil {
		return 0, "", err
	}
	var entries []map[string]any
	for p := range now {
		if _, ok := before[p]; !ok {
			entries = append(entries, map[string]any{"path": p, "mode": "100644", "type": "blob", "sha": nil})
		}
	}
	for p, e := range before {
		if n, ok := now[p]; !ok || n.SHA != e.SHA || n.Mode != e.Mode {
			entries = append(entries, map[string]any{"path": p, "mode": e.Mode, "type": "blob", "sha": e.SHA})
		}
	}
	if len(entries) == 0 {
		return 0, "", errors.New("main already matches the state before the merge")
	}
	var tree, commit struct {
		SHA string `json:"sha"`
	}
	if err := a.do(ctx, http.MethodPost, repo+"/git/trees", map[string]any{"base_tree": head.Tree.SHA, "tree": entries}, &tree); err != nil {
		return 0, "", err
	}
	if err := a.do(ctx, http.MethodPost, repo+"/git/commits", map[string]any{
		"message": title + "\n\nReverts-To: " + merge.Parents[0].SHA + "\nVenture-Loop-Smoke: " + mergeSHA,
		"tree":    tree.SHA, "parents": []string{ref.Object.SHA},
	}, &commit); err != nil {
		return 0, "", err
	}
	branch := "venture-loop/" + experiment + "/revert-" + mergeSHA[:min(12, len(mergeSHA))]
	if err := a.do(ctx, http.MethodPost, repo+"/git/refs", map[string]string{"ref": "refs/heads/" + branch, "sha": commit.SHA}, nil); err != nil {
		return 0, "", err
	}
	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		NodeID  string `json:"node_id"`
	}
	if err := a.do(ctx, http.MethodPost, repo+"/pulls", map[string]any{"title": title, "head": branch, "base": "main", "body": body}, &pr); err != nil {
		return 0, "", fmt.Errorf("%w (branch %s is left behind)", err, branch)
	}
	if err := a.enableAutoMerge(ctx, pr.NodeID); err != nil {
		return pr.Number, pr.HTMLURL, fmt.Errorf("revert PR #%d opened, auto-merge failed: %w", pr.Number, err)
	}
	return pr.Number, pr.HTMLURL, nil
}
