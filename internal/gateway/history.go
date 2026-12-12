package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dlddu/venture-loop/internal/ledger"
)

// Record appends an entry for another part of venture-loop (agent runs) to the
// same ledger, under the gateway's lock, so every line stays in one chain.
// The gateway's own types are refused: they have their own methods.
func (g *Gateway) Record(typ string, data any) (ledger.Entry, error) {
	switch typ {
	case EntryActionRequest, EntryActionResult, EntryWritesSwitch, EntryAgentToken, EntrySettlement:
		return ledger.Entry{}, fmt.Errorf("gateway: %s is written by the gateway itself", typ)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ledger.Append(typ, data)
}

// EntriesOf returns the ledger entries of one type, oldest first.
func (g *Gateway) EntriesOf(typ string) []ledger.Entry {
	var out []ledger.Entry
	for _, e := range g.ledger.Entries() {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// RequestSummary is one past request as agents see it in their history.
type RequestSummary struct {
	ID         int64     `json:"id"`
	Time       time.Time `json:"time"`
	Agent      string    `json:"agent"`
	Action     string    `json:"action"`
	Experiment string    `json:"experiment,omitempty"`
	Verdict    Verdict   `json:"verdict"`
	Rule       string    `json:"rule"`
	Outcome    string    `json:"outcome"`
	Reason     string    `json:"reason"`
	// Result is the executor's outcome when it ran: ok, or its error.
	Result string `json:"result,omitempty"`
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// RecentRequests returns the last n requests, oldest first, with what their
// executors did. Params are left out (they can hold whole files).
func (g *Gateway) RecentRequests(n int) []RequestSummary {
	entries := g.ledger.Entries()
	results := map[int64]string{}
	var out []RequestSummary
	for _, e := range entries {
		switch e.Type {
		case EntryActionResult:
			var r ActionResult
			if json.Unmarshal(e.Data, &r) == nil {
				if r.OK {
					results[r.RequestID] = "ok"
				} else {
					results[r.RequestID] = "error: " + clip(r.Error, 200)
				}
			}
		case EntryActionRequest:
			var r requestRecord
			if json.Unmarshal(e.Data, &r) == nil {
				out = append(out, RequestSummary{ID: e.Seq, Time: e.Time, Agent: r.Agent, Action: r.Action,
					Experiment: r.Experiment, Verdict: r.Verdict, Rule: r.Rule, Outcome: r.Outcome, Reason: clip(r.Reason, 300)})
			}
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	for i := range out {
		out[i].Result = results[out[i].ID]
	}
	return out
}

// IssueRunAgent issues a token for one agent run. It is the same as
// IssueAgent but sends no push: the runner reports each run once, at its end.
func (g *Gateway) IssueRunAgent(name, reason string) (string, error) {
	return g.issueAgent(name, "venture-loop runner", reason, false)
}

// RevokeRunAgent revokes a run's token without a push. A token that is
// already gone is not an error.
func (g *Gateway) RevokeRunAgent(name, reason string) error {
	err := g.revokeAgent(name, "venture-loop runner", reason, false)
	if errors.Is(err, ErrUnknownAgent) {
		return nil
	}
	return err
}

// LedgerSize is the number of ledger lines.
func (g *Gateway) LedgerSize() int { return len(g.ledger.Entries()) }
