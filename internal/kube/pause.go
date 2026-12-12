// Package kube carries out the gateway's actions on the cluster. There is one:
// experiment.pause, the first step of the emergency stop.
//
// The gateway's service account can do exactly this and no more: suspend the
// experiment's Flux Kustomization (so Flux does not undo the stop) and scale
// the experiment's Deployments to zero. The platform grants it per experiment
// namespace (venture-experiments, scripts/experiments.py).
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// ActionPause is the policy's name for this action.
const ActionPause = "experiment.pause"

// FluxNamespace holds every experiment's Kustomization (exp-<name>).
const FluxNamespace = "venture-experiments"

// Client talks to the Kubernetes API with the pod's service account.
type Client struct {
	Base  string
	Token func() (string, error)
	HTTP  *http.Client
}

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// InCluster builds a client from the pod's service account, or reports why not.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not in a cluster")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("service account CA: no certificate")
	}
	return &Client{
		Base: "https://" + host + ":" + port,
		Token: func() (string, error) { // re-read: the kubelet rotates it
			b, err := os.ReadFile(saDir + "/token")
			return strings.TrimSpace(string(b)), err
		},
		HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}},
	}, nil
}

func (c *Client) do(ctx context.Context, method, path, contentType string, body, out any) error {
	token, err := c.Token()
	if err != nil {
		return fmt.Errorf("kube token: %w", err)
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("kube %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("kube %s %s: %d %s", method, path, resp.StatusCode, msg)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

var experimentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,29}$`)

// Pause is the experiment.pause executor.
type Pause struct{ C *Client }

// Register adds experiment.pause to g.
func Register(g *gateway.Gateway, c *Client) { g.Register(ActionPause, Pause{c}) }

// Amount implements gateway.Executor: pausing moves no money.
func (p Pause) Amount(req gateway.Request) (int64, error) {
	if !experimentName.MatchString(req.Experiment) {
		return 0, errors.New("experiment is required: lowercase letters, digits and -, at most 30")
	}
	return 0, nil
}

// Execute suspends the experiment's Flux Kustomization, then scales every
// Deployment in its namespace to zero. Resuming is a person's call.
func (p Pause) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	if _, err := p.Amount(req); err != nil {
		return nil, err
	}
	if p.C == nil {
		return nil, errors.New("not running in a cluster")
	}
	ns := "exp-" + req.Experiment
	suspend := map[string]any{"spec": map[string]any{"suspend": true}}
	if err := p.C.do(ctx, http.MethodPatch,
		"/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/"+FluxNamespace+"/kustomizations/"+ns,
		"application/merge-patch+json", suspend, nil); err != nil {
		return nil, fmt.Errorf("suspend flux: %w", err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := p.C.do(ctx, http.MethodGet, "/apis/apps/v1/namespaces/"+ns+"/deployments", "", nil, &list); err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	scaled := []string{}
	for _, d := range list.Items {
		zero := map[string]any{"spec": map[string]any{"replicas": 0}}
		if err := p.C.do(ctx, http.MethodPatch, "/apis/apps/v1/namespaces/"+ns+"/deployments/"+d.Metadata.Name+"/scale",
			"application/merge-patch+json", zero, nil); err != nil {
			return nil, fmt.Errorf("scale %s: %w (already scaled: %v)", d.Metadata.Name, err, scaled)
		}
		scaled = append(scaled, d.Metadata.Name)
	}
	return json.Marshal(map[string]any{"experiment": req.Experiment, "flux_suspended": true, "scaled_to_zero": scaled})
}
