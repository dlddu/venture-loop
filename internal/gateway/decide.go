package gateway

import "github.com/dlddu/venture-loop/policy"

// Verdict is the gateway's answer to one request.
type Verdict string

const (
	VerdictAllow    Verdict = "allow"
	VerdictDeny     Verdict = "deny"
	VerdictApproval Verdict = "approval"
)

// Reasons a request gets its verdict. They are stable strings: the ledger and
// the agents read them.
const (
	ReasonPolicy         = "policy"
	ReasonUnknownAction  = "unknown_action"
	ReasonWritesDisabled = "writes_disabled"
	ReasonOverLimit      = "over_limit"
	ReasonInvalidAmount  = "invalid_amount"
	ReasonOverApproval   = "over_approval_limit"
)

// Decide is the whole permission rule. It is a pure function of the policy,
// the write switch and the request, so it can be tested exhaustively.
// Changing this file is a protected change: see .github/protected-paths.txt.
//
// Order matters:
//  1. An action that is not in the list is refused.
//  2. While the write switch is off, every write action is refused.
//     Safety actions (pausing an experiment) stay allowed.
//  3. A negative amount is refused.
//  4. The policy's own deny is final.
//  5. An amount above the action's max_amount is refused.
//  6. An amount above the action's approval_above goes to a person.
//  7. Otherwise the policy's verdict stands (allow or approval).
func Decide(p *policy.Policy, writesEnabled bool, req Request) (Verdict, string) {
	a, ok := p.Lookup(req.Action)
	if !ok {
		return VerdictDeny, ReasonUnknownAction
	}
	if a.Kind == policy.KindWrite && !writesEnabled {
		return VerdictDeny, ReasonWritesDisabled
	}
	if req.Amount < 0 {
		return VerdictDeny, ReasonInvalidAmount
	}
	if a.Verdict == policy.Deny {
		return VerdictDeny, ReasonPolicy
	}
	if a.MaxAmount != nil && req.Amount > *a.MaxAmount {
		return VerdictDeny, ReasonOverLimit
	}
	if a.ApprovalAbove != nil && req.Amount > *a.ApprovalAbove {
		return VerdictApproval, ReasonOverApproval
	}
	if a.Verdict == policy.Approval {
		return VerdictApproval, ReasonPolicy
	}
	return VerdictAllow, ReasonPolicy
}
