package kube

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/dlddu/venture-loop/internal/smoke"
)

// Rollout reads whether an experiment's last change is live: its Flux
// Kustomization (applied revision, Ready) and every Deployment in its
// namespace (observed, updated, available). It uses the same narrow rights as
// experiment.pause: get on the Kustomization, get/list on Deployments.
func (c *Client) Rollout(ctx context.Context, name string) (smoke.Rollout, error) {
	var out smoke.Rollout
	if c == nil {
		return out, fmt.Errorf("not running in a cluster")
	}
	var ks struct {
		Spec struct {
			Suspend bool `json:"suspend"`
		} `json:"spec"`
		Status struct {
			LastAppliedRevision string `json:"lastAppliedRevision"`
			Conditions          []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := c.do(ctx, http.MethodGet, "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/"+FluxNamespace+"/kustomizations/exp-"+name, "", nil, &ks); err != nil {
		return out, err
	}
	out.Suspended = ks.Spec.Suspend
	out.AppliedRevision = ks.Status.LastAppliedRevision
	for _, cd := range ks.Status.Conditions {
		if cd.Type == "Ready" {
			out.Ready = cd.Status == "True"
			if !out.Ready {
				out.Detail = cd.Message
			}
		}
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name       string `json:"name"`
				Generation int64  `json:"generation"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ObservedGeneration int64 `json:"observedGeneration"`
				UpdatedReplicas    int   `json:"updatedReplicas"`
				AvailableReplicas  int   `json:"availableReplicas"`
				Replicas           int   `json:"replicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/apis/apps/v1/namespaces/exp-"+name+"/deployments", "", nil, &list); err != nil {
		return out, err
	}
	out.RolledOut = true
	var waiting []string
	for _, d := range list.Items {
		want := 1
		if d.Spec.Replicas != nil {
			want = *d.Spec.Replicas
		}
		st := d.Status
		// Old pods still running (Replicas > want) mean the rollout is not over.
		if st.ObservedGeneration < d.Metadata.Generation || st.UpdatedReplicas < want || st.AvailableReplicas < want || st.Replicas > want {
			out.RolledOut = false
			msg := fmt.Sprintf("%s updated %d/%d available %d/%d", d.Metadata.Name, st.UpdatedReplicas, want, st.AvailableReplicas, want)
			if st.ObservedGeneration < d.Metadata.Generation {
				msg += fmt.Sprintf(", observed generation %d/%d", st.ObservedGeneration, d.Metadata.Generation)
			}
			if st.Replicas > want {
				msg += fmt.Sprintf(", %d pods (old still running)", st.Replicas)
			}
			waiting = append(waiting, msg)
		}
	}
	if len(waiting) > 0 {
		if out.Detail != "" {
			out.Detail += "; "
		}
		out.Detail += strings.Join(waiting, ", ")
	}
	return out, nil
}
