// Package policy loads the action list the gateway enforces.
//
// The list is embedded into the binary at build time, so the gateway only ever
// enforces the policy that was merged to main and built into the running image.
// Changing this directory is a protected change: see .github/protected-paths.txt.
package policy

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed actions.json
var embedded []byte

// Kind says whether an action is gated by the write switch.
type Kind string

const (
	// KindWrite actions are refused while the write switch is off.
	KindWrite Kind = "write"
	// KindSafety actions reduce risk (pausing an experiment) and stay allowed
	// while the write switch is off.
	KindSafety Kind = "safety"
)

// Verdict is the policy's default answer for an action.
type Verdict string

const (
	Allow    Verdict = "allow"
	Deny     Verdict = "deny"
	Approval Verdict = "approval"
)

// Action is one entry of the action list.
type Action struct {
	Name      string  `json:"name"`
	Kind      Kind    `json:"kind"`
	Verdict   Verdict `json:"verdict"`
	MaxAmount *int64  `json:"max_amount,omitempty"`
	// ApprovalAbove sends a request whose amount is above it to a person
	// instead of allowing it. MaxAmount still refuses outright above its limit.
	ApprovalAbove *int64 `json:"approval_above,omitempty"`
	// Currency is the unit of this action's amounts when it is not the
	// policy's currency (Polar prices are USD cents).
	Currency    string `json:"currency,omitempty"`
	Description string `json:"description,omitempty"`
}

// Policy is the parsed action list.
type Policy struct {
	Version  int      `json:"version"`
	Currency string   `json:"currency"`
	Actions  []Action `json:"actions"`

	byName map[string]Action
}

// Load parses the embedded action list.
func Load() (*Policy, error) { return Parse(embedded) }

// Parse parses and validates an action list.
func Parse(data []byte) (*Policy, error) {
	var p Policy
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	if p.Version != 1 {
		return nil, fmt.Errorf("policy: unsupported version %d", p.Version)
	}
	p.byName = make(map[string]Action, len(p.Actions))
	for _, a := range p.Actions {
		if a.Name == "" {
			return nil, fmt.Errorf("policy: action without a name")
		}
		if _, dup := p.byName[a.Name]; dup {
			return nil, fmt.Errorf("policy: duplicate action %q", a.Name)
		}
		switch a.Kind {
		case KindWrite, KindSafety:
		default:
			return nil, fmt.Errorf("policy: action %q: kind must be write or safety", a.Name)
		}
		switch a.Verdict {
		case Allow, Deny, Approval:
		default:
			return nil, fmt.Errorf("policy: action %q: verdict must be allow, deny or approval", a.Name)
		}
		if a.MaxAmount != nil && *a.MaxAmount < 0 {
			return nil, fmt.Errorf("policy: action %q: max_amount must not be negative", a.Name)
		}
		if a.ApprovalAbove != nil && *a.ApprovalAbove < 0 {
			return nil, fmt.Errorf("policy: action %q: approval_above must not be negative", a.Name)
		}
		p.byName[a.Name] = a
	}
	return &p, nil
}

// Lookup returns the action with the given name.
func (p *Policy) Lookup(name string) (Action, bool) {
	a, ok := p.byName[name]
	return a, ok
}
