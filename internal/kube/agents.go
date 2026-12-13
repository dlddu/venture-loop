package kube

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dlddu/venture-loop/internal/runs"
)

// AgentJobs runs each agent run as a Job in the agents namespace. The
// gateway's service account there may create Jobs and Secrets and read pods
// and their logs, nothing else (flux-cd-apps apps/venture-loop-agents).
type AgentJobs struct {
	C          *Client
	Namespace  string
	Image      string
	GatewayURL string
	// ClaudeSecret holds CLAUDE_CODE_OAUTH_TOKEN (ExternalSecret from SSM).
	ClaudeSecret string
}

// ExitUsageLimit is the agent image's exit code when the subscription's usage
// limit stopped it (agent/run.sh).
const ExitUsageLimit = 75

// ResultPrefix starts the line the agent image prints with its final report.
const ResultPrefix = "VL_RESULT "

func (a *AgentJobs) jobManifest(s runs.Spec) map[string]any {
	labels := map[string]string{"app.kubernetes.io/name": "venture-loop-agent", "venture-loop/run": strconv.FormatInt(s.Run, 10)}
	secretEnv := func(name, secret, key string) map[string]any {
		return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": secret, "key": key}}}
	}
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
						"name":  "agent",
						"image": a.Image,
						"env": []map[string]any{
							plain("VL_RUN", strconv.FormatInt(s.Run, 10)),
							plain("VL_TRIGGER", s.Trigger),
							plain("VL_MODEL", s.Model),
							plain("VL_GATEWAY_URL", a.GatewayURL),
							// leave time for the report before the Job's own deadline
							plain("VL_TIMEOUT", strconv.FormatInt(max(deadline-120, 60), 10)),
							plain("HOME", "/home/agent"),
							plain("DISABLE_AUTOUPDATER", "1"),
							secretEnv("VL_AGENT_TOKEN", s.Job, "token"),
							secretEnv("CLAUDE_CODE_OAUTH_TOKEN", a.ClaudeSecret, "CLAUDE_CODE_OAUTH_TOKEN"),
						},
						"resources": map[string]any{
							"requests": map[string]string{"cpu": "250m", "memory": "512Mi"},
							"limits":   map[string]string{"memory": "1536Mi"},
						},
						"securityContext": map[string]any{
							"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
							"capabilities": map[string]any{"drop": []string{"ALL"}},
						},
						"volumeMounts": []map[string]string{
							{"name": "home", "mountPath": "/home/agent"},
							{"name": "tmp", "mountPath": "/tmp"},
						},
					}},
					"volumes": []map[string]any{
						{"name": "home", "emptyDir": map[string]string{"sizeLimit": "1Gi"}},
						{"name": "tmp", "emptyDir": map[string]string{"sizeLimit": "512Mi"}},
					},
				},
			},
		},
	}
}

// Start creates the Job, then the run's token Secret owned by it, so the
// Secret goes when the Job's TTL removes the Job. The pod waits for the Secret.
func (a *AgentJobs) Start(ctx context.Context, s runs.Spec) error {
	if a.C == nil {
		return errors.New("not running in a cluster")
	}
	if a.Image == "" {
		return errors.New("AGENT_IMAGE is not set")
	}
	var job struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	base := "/apis/batch/v1/namespaces/" + a.Namespace + "/jobs"
	if err := a.C.do(ctx, http.MethodPost, base, "application/json", a.jobManifest(s), &job); err != nil {
		return err
	}
	secret := map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{
			"name": s.Job, "namespace": a.Namespace,
			"labels": map[string]string{"app.kubernetes.io/name": "venture-loop-agent"},
			"ownerReferences": []map[string]any{{
				"apiVersion": "batch/v1", "kind": "Job", "name": s.Job, "uid": job.Metadata.UID,
			}},
		},
		"stringData": map[string]string{"token": s.Token},
	}
	if err := a.C.do(ctx, http.MethodPost, "/api/v1/namespaces/"+a.Namespace+"/secrets", "application/json", secret, nil); err != nil {
		return fmt.Errorf("token secret: %w (the Job %s will fail on its own)", err, s.Job)
	}
	return nil
}

// Check reads the Job; when it has finished, the pod's exit code and the
// report line from its log.
func (a *AgentJobs) Check(ctx context.Context, name string) (runs.Status, error) {
	if a.C == nil {
		return runs.Status{}, errors.New("not running in a cluster")
	}
	var job struct {
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"conditions"`
		} `json:"status"`
	}
	err := a.C.do(ctx, http.MethodGet, "/apis/batch/v1/namespaces/"+a.Namespace+"/jobs/"+name, "", nil, &job)
	if err != nil {
		if strings.Contains(err.Error(), ": 404 ") {
			return runs.Status{Done: true, Outcome: runs.OutcomeLost}, nil
		}
		return runs.Status{}, err
	}
	st := runs.Status{}
	for _, c := range job.Status.Conditions {
		if c.Status != "True" {
			continue
		}
		switch c.Type {
		case "Complete":
			st.Done, st.Outcome = true, runs.OutcomeSucceeded
		case "Failed":
			st.Done, st.Outcome = true, runs.OutcomeFailed
			if c.Reason == "DeadlineExceeded" {
				st.Outcome = runs.OutcomeTimeout
			}
		}
	}
	if !st.Done {
		return st, nil
	}
	pod, code, err := a.podExit(ctx, name)
	if err != nil || pod == "" {
		return st, nil // the outcome stands without the details
	}
	st.ExitCode = code
	if code == ExitUsageLimit {
		st.Outcome = runs.OutcomeLimit
	}
	st.Result, st.CostUSD = a.report(ctx, pod)
	return st, nil
}

func (a *AgentJobs) podExit(ctx context.Context, job string) (string, int, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				ContainerStatuses []struct {
					State struct {
						Terminated *struct {
							ExitCode int `json:"exitCode"`
						} `json:"terminated"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	q := url.Values{"labelSelector": {"job-name=" + job}}
	if err := a.C.do(ctx, http.MethodGet, "/api/v1/namespaces/"+a.Namespace+"/pods?"+q.Encode(), "", nil, &list); err != nil {
		return "", 0, err
	}
	for _, p := range list.Items {
		for _, c := range p.Status.ContainerStatuses {
			if c.State.Terminated != nil {
				return p.Metadata.Name, c.State.Terminated.ExitCode, nil
			}
		}
		if p.Metadata.Name != "" {
			return p.Metadata.Name, 0, nil
		}
	}
	return "", 0, nil
}

// report finds the agent's VL_RESULT line in the pod log.
func (a *AgentJobs) report(ctx context.Context, pod string) (string, float64) {
	raw, err := a.C.raw(ctx, "/api/v1/namespaces/"+a.Namespace+"/pods/"+pod+"/log?tailLines=200")
	if err != nil {
		return "", 0
	}
	line := ""
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), ResultPrefix) {
			line = strings.TrimPrefix(sc.Text(), ResultPrefix)
		}
	}
	var res struct {
		Result  string  `json:"result"`
		CostUSD float64 `json:"total_cost_usd"`
	}
	if json.Unmarshal([]byte(line), &res) != nil {
		return "", 0
	}
	return res.Result, res.CostUSD
}

// raw GETs a text body (pod logs).
func (c *Client) raw(ctx context.Context, path string) (string, error) {
	token, err := c.Token()
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20)) // dev Jobs print their files
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("kube GET %s: %d", path, resp.StatusCode)
	}
	return string(b), nil
}

// ExperimentState is how an experiment stands in the cluster.
type ExperimentState struct {
	// Suspended: Flux no longer applies it (experiment.pause).
	Suspended bool
	// Ready and Desired count the pods of its Deployments.
	Ready, Desired int
	// Found is false when Flux has no Kustomization for it yet.
	Found bool
}

// Experiment reads an experiment's Flux Kustomization and Deployments, with
// the same narrow rights experiment.pause uses.
func (c *Client) Experiment(ctx context.Context, name string) (ExperimentState, error) {
	if c == nil {
		return ExperimentState{}, errors.New("not running in a cluster")
	}
	var ks struct {
		Spec struct {
			Suspend bool `json:"suspend"`
		} `json:"spec"`
	}
	err := c.do(ctx, http.MethodGet, "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/venture-experiments/kustomizations/exp-"+name, "", nil, &ks)
	if err != nil {
		if strings.Contains(err.Error(), ": 404 ") || strings.Contains(err.Error(), ": 403 ") {
			return ExperimentState{}, nil
		}
		return ExperimentState{}, err
	}
	st := ExperimentState{Found: true, Suspended: ks.Spec.Suspend}
	var list struct {
		Items []struct {
			Spec struct {
				Replicas *int `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ReadyReplicas int `json:"readyReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/apis/apps/v1/namespaces/exp-"+name+"/deployments", "", nil, &list); err != nil {
		return st, nil
	}
	for _, d := range list.Items {
		want := 1
		if d.Spec.Replicas != nil {
			want = *d.Spec.Replicas
		}
		st.Desired += want
		st.Ready += d.Status.ReadyReplicas
	}
	return st, nil
}
