package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"
)

// EntryAgentToken records an agent token being issued or revoked. Only the
// token's SHA-256 is written: the token itself is shown once, to whoever
// issued it, and is kept nowhere else.
const EntryAgentToken = "agent_token"

const (
	agentIssue  = "issue"
	agentRevoke = "revoke"
)

type agentEvent struct {
	Op     string `json:"op"`
	Name   string `json:"name"`
	Hash   string `json:"token_sha256,omitempty"`
	By     string `json:"by"`
	Reason string `json:"reason"`
}

// AgentInfo is what people see about an agent; never its token.
type AgentInfo struct {
	Name     string    `json:"name"`
	IssuedAt time.Time `json:"issued_at"`
	IssuedBy string    `json:"issued_by"`
}

type agent struct {
	hash string
	info AgentInfo
}

var (
	agentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	// ErrUnknownAgent is returned when revoking an agent that has no token.
	ErrUnknownAgent = errors.New("gateway: no such agent")
	// ErrBadAgentName rejects names the ledger and the policy can't use.
	ErrBadAgentName = errors.New("gateway: agent name must be lowercase letters, digits and -, at most 40")
)

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// applyAgent replays one agent_token entry. Callers hold g.mu or are in New.
func (g *Gateway) applyAgent(ev agentEvent, at time.Time) {
	if g.agents == nil {
		g.agents = map[string]agent{}
	}
	switch ev.Op {
	case agentIssue:
		g.agents[ev.Name] = agent{hash: ev.Hash, info: AgentInfo{Name: ev.Name, IssuedAt: at, IssuedBy: ev.By}}
	case agentRevoke:
		delete(g.agents, ev.Name)
	}
}

// IssueAgent makes a new token for name and returns it. Issuing for a name
// that already has one replaces it: the old token stops working at once.
func (g *Gateway) IssueAgent(name, by, reason string) (string, error) {
	return g.issueAgent(name, by, reason, true)
}

func (g *Gateway) issueAgent(name, by, reason string, push bool) (string, error) {
	if !agentName.MatchString(name) {
		return "", ErrBadAgentName
	}
	if by == "" || reason == "" {
		return "", errors.New("gateway: by and reason are required")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := "vl_agent_" + base64.RawURLEncoding.EncodeToString(raw)
	ev := agentEvent{Op: agentIssue, Name: name, Hash: hashToken(token), By: by, Reason: reason}

	g.mu.Lock()
	e, err := g.ledger.Append(EntryAgentToken, ev)
	if err == nil {
		g.applyAgent(ev, e.Time)
	}
	g.mu.Unlock()
	if err != nil {
		return "", fmt.Errorf("gateway: not recorded, no token issued: %w", err)
	}
	if push && g.notifier != nil {
		g.notifier.AgentChanged(agentIssue, name, by, reason)
	}
	return token, nil
}

// RevokeAgent stops name's token.
func (g *Gateway) RevokeAgent(name, by, reason string) error {
	return g.revokeAgent(name, by, reason, true)
}

func (g *Gateway) revokeAgent(name, by, reason string, push bool) error {
	if by == "" || reason == "" {
		return errors.New("gateway: by and reason are required")
	}
	g.mu.Lock()
	if _, ok := g.agents[name]; !ok {
		g.mu.Unlock()
		return ErrUnknownAgent
	}
	ev := agentEvent{Op: agentRevoke, Name: name, By: by, Reason: reason}
	e, err := g.ledger.Append(EntryAgentToken, ev)
	if err == nil {
		g.applyAgent(ev, e.Time)
	}
	g.mu.Unlock()
	if err != nil {
		return fmt.Errorf("gateway: not recorded, token still valid: %w", err)
	}
	if push && g.notifier != nil {
		g.notifier.AgentChanged(agentRevoke, name, by, reason)
	}
	return nil
}

// AgentFor returns the agent a bearer token belongs to. Lookup is by the
// token's hash, so timing says nothing about the stored tokens.
func (g *Gateway) AgentFor(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	h := hashToken(token)
	g.mu.Lock()
	defer g.mu.Unlock()
	for name, a := range g.agents {
		if a.hash == h {
			return name, true
		}
	}
	return "", false
}

// Agents lists the agents that have a token, by name.
func (g *Gateway) Agents() []AgentInfo {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AgentInfo, 0, len(g.agents))
	for _, a := range g.agents {
		out = append(out, a.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
