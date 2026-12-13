package approvals

import (
	"context"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/github"
	"github.com/dlddu/venture-loop/internal/kube"
	"github.com/dlddu/venture-loop/internal/settle"
)

// ExperimentSource is where the console's experiment list comes from: the
// experiments repository (what exists) and the cluster (how it stands).
type ExperimentSource struct {
	List   func(context.Context) ([]github.Experiment, error)
	State  func(context.Context, string) (kube.ExperimentState, error)
	Domain string // public sites are https://<name>.<Domain>

	mu      sync.Mutex
	cached  []github.Experiment
	fetched time.Time
}

// WithExperiments adds the experiment list to the console.
func (h *Handler) WithExperiments(s *ExperimentSource) *Handler {
	h.experiments = s
	return h
}

// experimentRow is one line of the console's list.
type experimentRow struct {
	Name, Hypothesis, URL string
	State, StateClass     string
	Lines                 []settle.Line // last 30 days, one per currency
}

// list caches the repository listing for two minutes: the console must not
// cost a GitHub call per experiment on every load.
func (s *ExperimentSource) list(ctx context.Context) []github.Experiment {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != nil && time.Since(s.fetched) < 2*time.Minute {
		return s.cached
	}
	exps, err := s.List(ctx)
	if err != nil {
		slog.Warn("experiment list", "error", err)
		return s.cached // last good list, possibly nil
	}
	s.cached, s.fetched = exps, time.Now()
	return exps
}

func (h *Handler) experimentRows(ctx context.Context, month settle.Report) []experimentRow {
	if h.experiments == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	byExp := map[string][]settle.Line{}
	for _, l := range month.Lines {
		byExp[l.Experiment] = append(byExp[l.Experiment], l)
	}
	var rows []experimentRow
	for _, e := range h.experiments.list(ctx) {
		row := experimentRow{Name: e.Name, Hypothesis: e.Hypothesis, Lines: byExp[e.Name]}
		if e.Public && h.experiments.Domain != "" {
			row.URL = "https://" + e.Name + "." + h.experiments.Domain
		}
		row.State, row.StateClass = "알 수 없음", ""
		if h.experiments.State != nil {
			st, err := h.experiments.State(ctx, e.Name)
			switch {
			case err != nil:
			case !st.Found:
				row.State = "배포 전"
			case st.Suspended:
				row.State, row.StateClass = "일시정지", "off"
			case st.Desired == 0:
				row.State = "워크로드 없음"
			case st.Ready >= st.Desired:
				row.State, row.StateClass = "떠 있음 "+strconv.Itoa(st.Ready)+"/"+strconv.Itoa(st.Desired), "on"
			default:
				row.State, row.StateClass = "준비 중 "+strconv.Itoa(st.Ready)+"/"+strconv.Itoa(st.Desired), "off"
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	return rows
}
