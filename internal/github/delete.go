package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// ActionDelete removes a whole experiment. The policy sends it to a person.
const ActionDelete = "experiment.delete"

// ApprovalContext is the commit status the experiments repository requires
// before a PR that removes an experiment (or touches the platform) merges.
const ApprovalContext = "review/manual-approval"

// DeleteParams are experiment.delete's optional params.
type DeleteParams struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

func parseDelete(req gateway.Request) (DeleteParams, error) {
	var p DeleteParams
	if !experimentName.MatchString(req.Experiment) {
		return p, errors.New("experiment is required: lowercase letters, digits and -, at most 30")
	}
	if len(req.Params) > 0 && string(req.Params) != "null" {
		dec := json.NewDecoder(bytes.NewReader(req.Params))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return p, fmt.Errorf("params: %w", err)
		}
	}
	p.Title = strings.TrimSpace(p.Title)
	if p.Title == "" {
		p.Title = "remove experiment " + req.Experiment
	}
	if len(p.Title) > 200 || strings.ContainsAny(p.Title, "\r\n") {
		return p, errors.New("title must be one line of at most 200 characters")
	}
	if len(p.Body) > 20000 {
		return p, errors.New("body is longer than 20000 characters")
	}
	return p, nil
}

// Delete is the experiment.delete executor. It runs only after a person
// approved the request on venture-loop's own approval page (PersonOnly), so it
// carries that approval to the experiments repository as the
// review/manual-approval status on the commit it opens as a PR.
type Delete struct{ App *App }

// RegisterDelete adds experiment.delete to g.
func RegisterDelete(g *gateway.Gateway, a *App) { g.Register(ActionDelete, Delete{a}) }

// PersonOnly implements gateway.PersonOnly: an approver's automatic answer
// must never remove an experiment.
func (Delete) PersonOnly() bool { return true }

// Amount implements gateway.Executor: removing moves no money.
func (Delete) Amount(req gateway.Request) (int64, error) {
	_, err := parseDelete(req)
	return 0, err
}

// Execute deletes every file under experiments/<experiment>/ on a new branch,
// marks the commit approved and opens the PR with auto-merge.
func (x Delete) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	p, err := parseDelete(req)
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
	var all struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := a.do(ctx, http.MethodGet, repo+"/git/trees/"+base.Tree.SHA+"?recursive=1", nil, &all); err != nil {
		return nil, err
	}
	if all.Truncated {
		return nil, errors.New("repository tree is too large to list in one call")
	}
	prefix := "experiments/" + req.Experiment + "/"
	var entries []map[string]any
	for _, e := range all.Tree {
		if e.Type == "blob" && strings.HasPrefix(e.Path, prefix) {
			entries = append(entries, map[string]any{"path": e.Path, "mode": "100644", "type": "blob", "sha": nil})
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("experiment %s is not on main", req.Experiment)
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
	out := map[string]any{"experiment": req.Experiment, "files": len(entries), "commit": commit.SHA, "approval_status": false, "auto_merge": false}
	// The status goes on before the PR opens, so the repository's first
	// protected-paths run already sees it. Without it the PR waits for a person.
	if err := a.doAs(ctx, statusPerms, http.MethodPost, repo+"/statuses/"+commit.SHA, map[string]string{
		"state": "success", "context": ApprovalContext,
		"description": fmt.Sprintf("venture-loop #%d: removal approved by a person", id),
	}, nil); err != nil {
		out["approval_status_error"] = err.Error()
	} else {
		out["approval_status"] = true
	}
	branch := "venture-loop/" + req.Experiment + "/delete-" + strconv.FormatInt(id, 10)
	if err := a.do(ctx, http.MethodPost, repo+"/git/refs",
		map[string]string{"ref": "refs/heads/" + branch, "sha": commit.SHA}, nil); err != nil {
		return nil, err
	}
	body := strings.TrimSpace(p.Body)
	if body != "" {
		body += "\n\n"
	}
	body += fmt.Sprintf("---\nventure-loop 게이트웨이 요청 #%d (에이전트 %s): 실험 %s 제거, 사람 승인 후 실행.\n사유: %s", id, req.Agent, req.Experiment, req.Reason)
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
	out["number"], out["url"], out["branch"] = pr.Number, pr.HTMLURL, branch
	if err := a.enableAutoMerge(ctx, pr.NodeID); err != nil {
		out["auto_merge_error"] = err.Error()
	} else {
		out["auto_merge"] = true
	}
	return json.Marshal(out)
}
