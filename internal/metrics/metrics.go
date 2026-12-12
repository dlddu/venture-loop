// Package metrics serves venture-loop's Prometheus metrics on their own port,
// which only Alloy (the alloy namespace) may reach.
//
// Almost everything is read from the ledger on each scrape, so the numbers are
// the ledger's and survive restarts. Webhook results are counted in memory
// (a refused webhook is never written to the ledger).
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/runs"
	"github.com/dlddu/venture-loop/internal/settle"
)

// Source is where the numbers come from.
type Source struct {
	GW       *gateway.Gateway
	Runs     *runs.Runner // nil: agent runs are off
	Webhooks func() map[string]int64
	Version  string
	Now      func() time.Time
}

// Handler serves GET /metrics.
func Handler(s Source) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		s.write(w)
	})
	return mux
}

func esc(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

type writer struct {
	w    io.Writer
	seen map[string]bool
}

func (m *writer) head(name, typ, help string) {
	if m.seen[name] {
		return
	}
	m.seen[name] = true
	fmt.Fprintf(m.w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

// sample writes one line; labels are name, value pairs.
func (m *writer) sample(name string, v float64, labels ...string) {
	var b strings.Builder
	b.WriteString(name)
	if len(labels) > 0 {
		b.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `%s="%s"`, labels[i], esc(labels[i+1]))
		}
		b.WriteByte('}')
	}
	fmt.Fprintf(m.w, "%s %g\n", b.String(), v)
}

func b2f(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

type pair struct{ a, b string }

func sortedKeys[V any](m map[pair]V) []pair {
	keys := make([]pair, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].a != keys[j].a {
			return keys[i].a < keys[j].a
		}
		return keys[i].b < keys[j].b
	})
	return keys
}

func (s Source) write(out io.Writer) {
	m := &writer{w: out, seen: map[string]bool{}}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}

	m.head("venture_loop_build_info", "gauge", "Always 1; the version label is the running commit.")
	m.sample("venture_loop_build_info", 1, "version", s.Version)

	st := s.GW.Status()
	m.head("venture_loop_writes_enabled", "gauge", "1 when the write switch is on.")
	m.sample("venture_loop_writes_enabled", b2f(st.WritesEnabled))
	m.head("venture_loop_pending_approvals", "gauge", "Requests waiting for a person.")
	m.sample("venture_loop_pending_approvals", float64(len(s.GW.Pending())))
	m.head("venture_loop_ledger_entries", "gauge", "Lines in the ledger.")
	m.sample("venture_loop_ledger_entries", float64(s.GW.LedgerSize()))

	requests, results := map[pair]int{}, map[pair]int{}
	for _, r := range s.GW.RecentRequests(1 << 30) {
		requests[pair{r.Action, string(r.Verdict)}]++
		switch {
		case r.Result == "ok":
			results[pair{r.Action, "ok"}]++
		case r.Result != "":
			results[pair{r.Action, "error"}]++
		}
	}
	m.head("venture_loop_requests_total", "counter", "Gateway requests by action and verdict.")
	for _, k := range sortedKeys(requests) {
		m.sample("venture_loop_requests_total", float64(requests[k]), "action", k.a, "verdict", k.b)
	}
	m.head("venture_loop_action_results_total", "counter", "Executor results by action: ok or error.")
	for _, k := range sortedKeys(results) {
		m.sample("venture_loop_action_results_total", float64(results[k]), "action", k.a, "result", k.b)
	}

	if s.Webhooks != nil {
		m.head("venture_loop_webhooks_total", "counter", "Polar webhooks since the process started, by result.")
		counts := s.Webhooks()
		names := make([]string, 0, len(counts))
		for k := range counts {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			m.sample("venture_loop_webhooks_total", float64(counts[k]), "result", k)
		}
	}

	if s.Runs != nil {
		outcomes := map[pair]int{}
		var running, lastStart, lastEnd, cost float64
		for _, r := range s.Runs.Runs() {
			if r.Ended.IsZero() {
				running = 1
			} else {
				outcomes[pair{r.Outcome, ""}]++
			}
			if r.Outcome == "skipped" {
				continue
			}
			lastStart = float64(r.Started.Unix())
			if !r.Ended.IsZero() {
				lastEnd = float64(r.Ended.Unix())
			}
			cost += r.CostUSD
		}
		m.head("venture_loop_agent_runs_total", "counter", "Finished agent runs by outcome (skipped = a scheduled hour the budget did not allow).")
		for _, k := range sortedKeys(outcomes) {
			m.sample("venture_loop_agent_runs_total", float64(outcomes[k]), "outcome", k.a)
		}
		m.head("venture_loop_agent_run_running", "gauge", "1 while a run is going.")
		m.sample("venture_loop_agent_run_running", running)
		m.head("venture_loop_agent_runs_today", "gauge", "Runs counted against today's budget (KST).")
		m.sample("venture_loop_agent_runs_today", float64(s.Runs.UsedToday()))
		m.head("venture_loop_agent_runs_daily_cap", "gauge", "The daily run budget.")
		m.sample("venture_loop_agent_runs_daily_cap", float64(s.Runs.Cfg.DailyCap))
		m.head("venture_loop_agent_run_last_start_timestamp_seconds", "gauge", "When the last run started (0: never).")
		m.sample("venture_loop_agent_run_last_start_timestamp_seconds", lastStart)
		m.head("venture_loop_agent_run_last_end_timestamp_seconds", "gauge", "When the last run ended (0: never).")
		m.sample("venture_loop_agent_run_last_end_timestamp_seconds", lastEnd)
		m.head("venture_loop_agent_run_cost_usd_total", "counter", "Claude Code's API-price estimate of all runs; with a subscription a usage gauge, not money spent.")
		m.sample("venture_loop_agent_run_cost_usd_total", cost)
	}

	month := s.GW.Settle(now.AddDate(0, 0, -30), now)
	from, to := settle.Day(now)
	today := s.GW.Settle(from, to)
	type windowLine struct {
		window string
		line   settle.Line
	}
	var lines []windowLine
	for _, l := range month.Lines {
		lines = append(lines, windowLine{"30d", l})
	}
	for _, l := range today.Lines {
		lines = append(lines, windowLine{"today", l})
	}
	// one family at a time: the text format wants each family's samples together
	families := []struct {
		name, help string
		value      func(settle.Line) float64
	}{
		{"venture_loop_revenue_minor", "Revenue by experiment and currency in minor units (cents), for the window (30d, today KST).", func(l settle.Line) float64 { return float64(l.Revenue) }},
		{"venture_loop_net_profit_minor", "Net profit by experiment and currency in minor units, for the window.", func(l settle.Line) float64 { return float64(l.NetProfit) }},
		{"venture_loop_orders", "Paid orders by experiment, for the window.", func(l settle.Line) float64 { return float64(l.Orders) }},
	}
	for _, f := range families {
		m.head(f.name, "gauge", f.help)
		for _, wl := range lines {
			m.sample(f.name, f.value(wl.line), "experiment", wl.line.Experiment, "currency", wl.line.Currency, "window", wl.window)
		}
	}
}
