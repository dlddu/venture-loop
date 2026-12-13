package kube

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/dlddu/venture-loop/internal/dev"
)

// DevJobs runs each dev run as a Job in the agents namespace, with the same
// rights as agent runs (create Jobs and Secrets, read pods and logs). The dev
// Job holds no gateway token and no GitHub credential: only the Claude token,
// and the task in a Secret it owns.
type DevJobs struct {
	C         *Client
	Namespace string
	Image     string
	// Repo is the public clone URL the Job starts from.
	Repo         string
	ClaudeSecret string
}

// Lines the dev image prints (agent/dev/run.sh).
const (
	DevResultPrefix = "VL_DEV_RESULT "
	DevFilesPrefix  = "VL_DEV_FILES "
)

func (a *DevJobs) manifest(s dev.Spec) map[string]any {
	labels := map[string]string{"app.kubernetes.io/name": "venture-loop-dev-agent", "venture-loop/dev-run": strconv.FormatInt(s.Run, 10)}
	plain := func(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }
	deadline := int64(s.Deadline.Seconds())
	return map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": s.Job, "namespace": a.Namespace, "labels": labels},
		"spec": map[string]any{
			"backoffLimit":            0,
			"activeDeadlineSeconds":   deadline,
			"ttlSecondsAfterFinished": 3 * 24 * 3600,
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"restartPolicy":                "Never",
					"automountServiceAccountToken": false,
					"enableServiceLinks":           false,
					"imagePullSecrets":             []map[string]string{{"name": "ghcr"}},
					"securityContext": map[string]any{
						"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000,
						"seccompProfile": map[string]string{"type": "RuntimeDefault"},
					},
					"containers": []map[string]any{{
						"name":  "dev",
						"image": a.Image,
						"env": []map[string]any{
							plain("VL_RUN", strconv.FormatInt(s.Run, 10)),
							plain("VL_ISSUE", strconv.Itoa(s.Issue)),
							plain("VL_ATTEMPT", strconv.Itoa(s.Attempt)),
							plain("VL_BRANCH", s.Branch),
							plain("VL_MODEL", s.Model),
							plain("VL_REPO", a.Repo),
							plain("VL_TASK_FILE", "/task/task.md"),
							plain("VL_TIMEOUT", strconv.FormatInt(max(deadline-180, 60), 10)),
							plain("HOME", "/home/agent"),
							plain("DISABLE_AUTOUPDATER", "1"),
							{"name": "CLAUDE_CODE_OAUTH_TOKEN", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": a.ClaudeSecret, "key": "CLAUDE_CODE_OAUTH_TOKEN"}}},
						},
						"resources": map[string]any{
							"requests": map[string]string{"cpu": "500m", "memory": "1Gi"},
							"limits":   map[string]string{"memory": "2Gi"},
						},
						"securityContext": map[string]any{
							"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
							"capabilities": map[string]any{"drop": []string{"ALL"}},
						},
						"volumeMounts": []map[string]any{
							{"name": "home", "mountPath": "/home/agent"},
							{"name": "tmp", "mountPath": "/tmp"},
							{"name": "task", "mountPath": "/task", "readOnly": true},
						},
					}},
					"volumes": []map[string]any{
						{"name": "home", "emptyDir": map[string]string{"sizeLimit": "4Gi"}},
						{"name": "tmp", "emptyDir": map[string]string{"sizeLimit": "1Gi"}},
						{"name": "task", "secret": map[string]any{"secretName": s.Job}},
					},
				},
			},
		},
	}
}

// Start implements dev.Launcher: the Job, then its task Secret owned by it.
func (a *DevJobs) Start(ctx context.Context, s dev.Spec) error {
	if a.C == nil {
		return errors.New("not running in a cluster")
	}
	if a.Image == "" {
		return errors.New("DEV_AGENT_IMAGE is not set")
	}
	var job struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if err := a.C.do(ctx, http.MethodPost, "/apis/batch/v1/namespaces/"+a.Namespace+"/jobs", "application/json", a.manifest(s), &job); err != nil {
		return err
	}
	secret := map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{
			"name": s.Job, "namespace": a.Namespace,
			"labels":          map[string]string{"app.kubernetes.io/name": "venture-loop-dev-agent"},
			"ownerReferences": []map[string]any{{"apiVersion": "batch/v1", "kind": "Job", "name": s.Job, "uid": job.Metadata.UID}},
		},
		"stringData": map[string]string{"task.md": s.Task},
	}
	if err := a.C.do(ctx, http.MethodPost, "/api/v1/namespaces/"+a.Namespace+"/secrets", "application/json", secret, nil); err != nil {
		return fmt.Errorf("task secret: %w (the Job %s will fail on its own)", err, s.Job)
	}
	return nil
}

// Check implements dev.Launcher.
func (a *DevJobs) Check(ctx context.Context, name string) (dev.Status, error) {
	if a.C == nil {
		return dev.Status{}, errors.New("not running in a cluster")
	}
	jobs := &AgentJobs{C: a.C, Namespace: a.Namespace}
	st, err := jobs.Check(ctx, name)
	if err != nil {
		return dev.Status{}, err
	}
	out := dev.Status{Done: st.Done, ExitCode: st.ExitCode}
	if !st.Done {
		return out, nil
	}
	switch st.Outcome {
	case "succeeded":
	case "usage_limit":
		out.Outcome = dev.OutcomeLimit
	case "timeout":
		out.Outcome = dev.OutcomeTimeout
	case "lost":
		out.Outcome = dev.OutcomeLost
	default:
		out.Outcome = dev.OutcomeFailed
	}
	pod, _, err := jobs.podExit(ctx, name)
	if err != nil || pod == "" {
		return out, nil
	}
	raw, err := a.C.raw(ctx, "/api/v1/namespaces/"+a.Namespace+"/pods/"+pod+"/log")
	if err != nil {
		return out, nil
	}
	parseDevLog(raw, &out)
	return out, nil
}

// parseDevLog reads the result and the changed files from the dev Job's log.
func parseDevLog(raw string, out *dev.Status) {
	var files string
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, DevResultPrefix):
			var res struct {
				Result   string  `json:"result"`
				ChecksOK bool    `json:"checks_ok"`
				Base     string  `json:"base"`
				CostUSD  float64 `json:"total_cost_usd"`
			}
			if json.Unmarshal([]byte(strings.TrimPrefix(line, DevResultPrefix)), &res) == nil {
				out.Report, out.ChecksOK, out.Base, out.CostUSD = res.Result, res.ChecksOK, res.Base, res.CostUSD
			}
		case strings.HasPrefix(line, DevFilesPrefix):
			files = strings.TrimPrefix(line, DevFilesPrefix)
		}
	}
	if files == "" {
		return
	}
	gz, err := base64.StdEncoding.DecodeString(files)
	if err != nil {
		out.ChecksOK = false
		return
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		out.ChecksOK = false
		return
	}
	plain, err := io.ReadAll(io.LimitReader(zr, 8<<20))
	if err != nil || json.Unmarshal(plain, &out.Files) != nil {
		out.ChecksOK, out.Files = false, nil
	}
}
