package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/dev"
)

// devPerms is what the dev runner needs in venture-loop's own repository:
// branches and PRs, issue labels and comments, and reading CI. Nothing else.
var devPerms = map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "checks": "read"}

// DevRepo is venture-loop's repository as the dev runner uses it (dev.Repo).
// App.Repo must be that repository; Owner is the only account whose issues
// and labels count.
type DevRepo struct {
	App   *App
	Owner string
	// Check is the required check CI is read from.
	Check string
}

func (d *DevRepo) do(ctx context.Context, method, p string, body, out any) error {
	return d.App.doAs(ctx, devPerms, method, "/repos/"+d.App.Repo+p, body, out)
}

// ReadyIssues implements dev.Repo: open issues labeled agent:ready, written by
// the owner, whose agent:ready label the owner put on last. Oldest first.
func (d *DevRepo) ReadyIssues(ctx context.Context) ([]dev.Issue, error) {
	var list []struct {
		Number      int             `json:"number"`
		Title       string          `json:"title"`
		Body        string          `json:"body"`
		PullRequest *map[string]any `json:"pull_request"`
		User        struct {
			Login string `json:"login"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	q := url.Values{"labels": {dev.LabelReady}, "state": {"open"}, "sort": {"created"}, "direction": {"asc"}, "per_page": {"20"}}
	if err := d.do(ctx, http.MethodGet, "/issues?"+q.Encode(), nil, &list); err != nil {
		return nil, err
	}
	var out []dev.Issue
	for _, is := range list {
		if is.PullRequest != nil || !strings.EqualFold(is.User.Login, d.Owner) {
			continue
		}
		ok, err := d.labeledByOwner(ctx, is.Number)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		issue := dev.Issue{Number: is.Number, Title: is.Title, Body: is.Body}
		for _, l := range is.Labels {
			switch l.Name {
			case "bug", "feature", "maintenance":
				issue.Kind = l.Name
			}
		}
		out = append(out, issue)
	}
	return out, nil
}

func (d *DevRepo) labeledByOwner(ctx context.Context, issue int) (bool, error) {
	var events []struct {
		Event string `json:"event"`
		Actor struct {
			Login string `json:"login"`
		} `json:"actor"`
		Label struct {
			Name string `json:"name"`
		} `json:"label"`
	}
	if err := d.do(ctx, http.MethodGet, "/issues/"+strconv.Itoa(issue)+"/events?per_page=100", nil, &events); err != nil {
		return false, err
	}
	last := ""
	for _, e := range events {
		if e.Event == "labeled" && e.Label.Name == dev.LabelReady {
			last = e.Actor.Login
		}
	}
	return last != "" && strings.EqualFold(last, d.Owner), nil
}

// Labels implements dev.Repo.
func (d *DevRepo) Labels(ctx context.Context, issue int, add, remove []string) error {
	n := strconv.Itoa(issue)
	var errs []error
	if len(add) > 0 {
		if err := d.do(ctx, http.MethodPost, "/issues/"+n+"/labels", map[string][]string{"labels": add}, nil); err != nil {
			errs = append(errs, err)
		}
	}
	for _, l := range remove {
		if err := d.do(ctx, http.MethodDelete, "/issues/"+n+"/labels/"+url.PathEscape(l), nil, nil); err != nil && !strings.Contains(err.Error(), ": 404 ") {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Comment implements dev.Repo.
func (d *DevRepo) Comment(ctx context.Context, issue int, body string) error {
	return d.do(ctx, http.MethodPost, "/issues/"+strconv.Itoa(issue)+"/comments", map[string]string{"body": body}, nil)
}

const (
	maxDevFiles = 100
	maxDevBytes = 2 << 20
)

func (d *DevRepo) commitFiles(ctx context.Context, parent, message string, files []dev.File) (string, error) {
	if len(files) == 0 || len(files) > maxDevFiles {
		return "", fmt.Errorf("want 1..%d files, got %d", maxDevFiles, len(files))
	}
	var base struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := d.do(ctx, http.MethodGet, "/git/commits/"+parent, nil, &base); err != nil {
		return "", err
	}
	total, seen := 0, map[string]bool{}
	entries := make([]map[string]any, 0, len(files))
	for i, f := range files {
		if err := checkPath(f.Path); err != nil {
			return "", fmt.Errorf("files[%d]: %w", i, err)
		}
		if seen[f.Path] {
			return "", fmt.Errorf("files[%d]: %q twice", i, f.Path)
		}
		seen[f.Path] = true
		e := map[string]any{"path": f.Path, "mode": "100644", "type": "blob"}
		if f.Delete {
			e["sha"] = nil
		} else {
			total += len(f.ContentBase64) * 3 / 4
			if total > maxDevBytes {
				return "", fmt.Errorf("files are larger than %d bytes in all", maxDevBytes)
			}
			var blob struct {
				SHA string `json:"sha"`
			}
			if err := d.do(ctx, http.MethodPost, "/git/blobs", map[string]string{"content": f.ContentBase64, "encoding": "base64"}, &blob); err != nil {
				return "", err
			}
			e["sha"] = blob.SHA
		}
		entries = append(entries, e)
	}
	var tree, commit struct {
		SHA string `json:"sha"`
	}
	if err := d.do(ctx, http.MethodPost, "/git/trees", map[string]any{"base_tree": base.Tree.SHA, "tree": entries}, &tree); err != nil {
		return "", err
	}
	if err := d.do(ctx, http.MethodPost, "/git/commits", map[string]any{"message": message, "tree": tree.SHA, "parents": []string{parent}}, &commit); err != nil {
		return "", err
	}
	return commit.SHA, nil
}

// OpenPR implements dev.Repo. The PR does not merge by itself: the judge
// workflow decides that from .agent/autonomy.yml.
func (d *DevRepo) OpenPR(ctx context.Context, base, branch, title, body string, files []dev.File) (int, string, string, error) {
	if !strings.HasPrefix(branch, "agent/") {
		return 0, "", "", errors.New("dev branches start with agent/")
	}
	head, err := d.commitFiles(ctx, base, title, files)
	if err != nil {
		return 0, "", "", err
	}
	if err := d.do(ctx, http.MethodPost, "/git/refs", map[string]string{"ref": "refs/heads/" + branch, "sha": head}, nil); err != nil {
		return 0, "", "", err
	}
	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := d.do(ctx, http.MethodPost, "/pulls", map[string]any{"title": title, "head": branch, "base": "main", "body": body}, &pr); err != nil {
		return 0, "", "", fmt.Errorf("%w (branch %s is left behind)", err, branch)
	}
	return pr.Number, pr.HTMLURL, head, nil
}

// Push implements dev.Repo: a commit on the branch's head, fast-forward only.
func (d *DevRepo) Push(ctx context.Context, branch, message string, files []dev.File) (string, error) {
	if !strings.HasPrefix(branch, "agent/") {
		return "", errors.New("dev branches start with agent/")
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := d.do(ctx, http.MethodGet, "/git/ref/heads/"+branch, nil, &ref); err != nil {
		return "", err
	}
	head, err := d.commitFiles(ctx, ref.Object.SHA, message, files)
	if err != nil {
		return "", err
	}
	if err := d.do(ctx, http.MethodPatch, "/git/refs/heads/"+branch, map[string]any{"sha": head, "force": false}, nil); err != nil {
		return "", err
	}
	return head, nil
}

// CI implements dev.Repo: the required check on sha, and what failed.
func (d *DevRepo) CI(ctx context.Context, sha string) (dev.CI, error) {
	var runs struct {
		CheckRuns []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			Output     struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
			} `json:"output"`
		} `json:"check_runs"`
	}
	if err := d.do(ctx, http.MethodGet, "/commits/"+sha+"/check-runs?per_page=100", nil, &runs); err != nil {
		return dev.CI{}, err
	}
	check := d.Check
	if check == "" {
		check = "pr-gate"
	}
	var out dev.CI
	for _, c := range runs.CheckRuns {
		if c.Name == check && c.Status == "completed" {
			out.Done, out.Passed = true, c.Conclusion == "success"
		}
	}
	if !out.Done || out.Passed {
		return out, nil
	}
	var b strings.Builder
	for _, c := range runs.CheckRuns {
		if c.Status != "completed" || c.Conclusion == "success" || c.Conclusion == "skipped" || c.Name == check {
			continue
		}
		fmt.Fprintf(&b, "### %s: %s\n%s\n", c.Name, c.Conclusion, strings.TrimSpace(c.Output.Title+"\n"+c.Output.Summary))
		var notes []struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			Message   string `json:"message"`
		}
		if d.do(ctx, http.MethodGet, "/check-runs/"+strconv.FormatInt(c.ID, 10)+"/annotations?per_page=30", nil, &notes) == nil {
			for _, n := range notes {
				fmt.Fprintf(&b, "- %s:%d %s\n", n.Path, n.StartLine, n.Message)
			}
		}
	}
	out.Summary = b.String()
	return out, nil
}

// PRState implements dev.Repo.
func (d *DevRepo) PRState(ctx context.Context, number int) (bool, bool, error) {
	var pr struct {
		State  string `json:"state"`
		Merged bool   `json:"merged"`
	}
	if err := d.do(ctx, http.MethodGet, "/pulls/"+strconv.Itoa(number), nil, &pr); err != nil {
		return false, false, err
	}
	return pr.Merged, pr.State == "closed", nil
}

// ReviewPR is an open agent PR waiting for the owner's review.
type ReviewPR struct {
	Number  int
	Title   string
	Issue   int      // the issue its body closes (Closes #N), 0 if none
	Labels  []string // the PR's labels (risk:low / risk:human once judged)
	CI      string   // required check: "pass", "fail" or "pending"
	Created time.Time
}

var closesRe = regexp.MustCompile(`(?i)\bcloses\s+#(\d+)`)

// ReviewPRs lists open PRs whose head branch starts with agent/, oldest first,
// with their labels, the issue they close and the required check's result.
func (d *DevRepo) ReviewPRs(ctx context.Context) ([]ReviewPR, error) {
	var list []struct {
		Number    int       `json:"number"`
		Title     string    `json:"title"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		Head      struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	q := url.Values{"state": {"open"}, "sort": {"created"}, "direction": {"asc"}, "per_page": {"100"}}
	if err := d.do(ctx, http.MethodGet, "/pulls?"+q.Encode(), nil, &list); err != nil {
		return nil, err
	}
	var out []ReviewPR
	for _, p := range list {
		if !strings.HasPrefix(p.Head.Ref, "agent/") {
			continue
		}
		pr := ReviewPR{Number: p.Number, Title: p.Title, Created: p.CreatedAt}
		if m := closesRe.FindStringSubmatch(p.Body); m != nil {
			pr.Issue, _ = strconv.Atoi(m[1])
		}
		for _, l := range p.Labels {
			pr.Labels = append(pr.Labels, l.Name)
		}
		ci, err := d.CI(ctx, p.Head.SHA)
		if err != nil {
			return nil, err
		}
		switch {
		case !ci.Done:
			pr.CI = "pending"
		case ci.Passed:
			pr.CI = "pass"
		default:
			pr.CI = "fail"
		}
		out = append(out, pr)
	}
	return out, nil
}
