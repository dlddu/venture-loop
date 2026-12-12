// Package settle turns ledger entries into per-experiment money: revenue,
// refunds, the payment provider's fee, costs and net profit.
//
// Everything is computed from the ledger alone, so the same ledger always
// gives the same numbers, and a snapshot in the audit bucket can be
// re-settled by anyone.
package settle

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/ledger"
)

// Ledger entry types this package reads.
const (
	EntryPayment = "payment_event"
	EntryCost    = "cost"
)

// Fee for Polar. Settlement uses the fee Polar reports on the order
// (platform_fee_amount). Only when Polar reports none, or reports it in another
// currency, it falls back to this estimate on the total the customer paid:
// the Starter plan rate, 5% + 50 minor units (polar.sh pricing, 2026-11).
// Extra card and payout fees are not in either and show up in payouts.
// the customer paid. The real fee shows up in Polar's payouts; this keeps net
// profit honest until payouts are reconciled.
const (
	FeeBasisPoints = 500
	FeeFixedMinor  = 50
)

// PaymentRecord is what the gateway writes for each order webhook.
type PaymentRecord struct {
	WebhookID      string `json:"webhook_id"`
	Type           string `json:"type"`
	OrderID        string `json:"order_id"`
	Experiment     string `json:"experiment"`
	Currency       string `json:"currency"`
	NetAmount      int64  `json:"net_amount"`
	TotalAmount    int64  `json:"total_amount"`
	TaxAmount      int64  `json:"tax_amount"`
	RefundedAmount int64  `json:"refunded_amount"`
	BillingReason  string `json:"billing_reason,omitempty"`
	ProductID      string `json:"product_id,omitempty"`
	ProductName    string `json:"product_name,omitempty"`
	PlatformFee    int64  `json:"platform_fee,omitempty"`
	PlatformFeeCur string `json:"platform_fee_currency,omitempty"`
}

// CostRecord is a cost charged to an experiment (cluster share, AI API, card).
type CostRecord struct {
	Experiment string `json:"experiment"`
	Currency   string `json:"currency"`
	Amount     int64  `json:"amount"`
	Kind       string `json:"kind"`
	Note       string `json:"note,omitempty"`
}

// Line is one experiment in one currency. Amounts are in minor units.
type Line struct {
	Experiment string `json:"experiment"`
	Currency   string `json:"currency"`
	Orders     int    `json:"orders"`
	Revenue    int64  `json:"revenue"`
	Refunds    int64  `json:"refunds"`
	Fees       int64  `json:"fees"`
	// FeesEstimated counts the paid orders whose fee was estimated because
	// Polar did not report one; 0 means Fees is Polar's own figure.
	FeesEstimated int   `json:"fees_estimated"`
	Costs         int64 `json:"costs"`
	NetProfit     int64 `json:"net_profit"`
}

// Report is a settlement over [From, To).
type Report struct {
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	Lines []Line    `json:"lines"`
}

type key struct{ exp, cur string }

// Compute settles the entries recorded in [from, to).
//
// Revenue is the order's net amount (after discounts, before tax: the tax is
// not ours). Refunds use the largest refunded amount seen per order, because
// Polar reports the running total on every refund event.
func Compute(entries []ledger.Entry, from, to time.Time) Report {
	lines := map[key]*Line{}
	line := func(exp, cur string) *Line {
		cur = strings.ToLower(cur)
		k := key{exp, cur}
		if lines[k] == nil {
			lines[k] = &Line{Experiment: exp, Currency: cur}
		}
		return lines[k]
	}
	type refundKey struct {
		order string
		k     key
	}
	refunded := map[refundKey]int64{}

	for _, e := range entries {
		if e.Time.Before(from) || !e.Time.Before(to) {
			continue
		}
		switch e.Type {
		case EntryPayment:
			var p PaymentRecord
			if json.Unmarshal(e.Data, &p) != nil {
				continue
			}
			l := line(p.Experiment, p.Currency)
			if p.Type == "order.paid" {
				l.Orders++
				l.Revenue += p.NetAmount
				if p.PlatformFee > 0 && (p.PlatformFeeCur == "" || strings.EqualFold(p.PlatformFeeCur, l.Currency)) {
					l.Fees += p.PlatformFee
				} else {
					l.Fees += p.TotalAmount*FeeBasisPoints/10000 + FeeFixedMinor
					l.FeesEstimated++
				}
			}
			if p.RefundedAmount > 0 {
				rk := refundKey{p.OrderID, key{l.Experiment, l.Currency}}
				if p.RefundedAmount > refunded[rk] {
					refunded[rk] = p.RefundedAmount
				}
			}
		case EntryCost:
			var c CostRecord
			if json.Unmarshal(e.Data, &c) != nil {
				continue
			}
			line(c.Experiment, c.Currency).Costs += c.Amount
		}
	}
	for rk, amount := range refunded {
		lines[rk.k].Refunds += amount
	}

	out := Report{From: from, To: to, Lines: []Line{}}
	for _, l := range lines {
		l.NetProfit = l.Revenue - l.Refunds - l.Fees - l.Costs
		out.Lines = append(out.Lines, *l)
	}
	sort.Slice(out.Lines, func(i, j int) bool {
		a, b := out.Lines[i], out.Lines[j]
		if a.Experiment != b.Experiment {
			return a.Experiment < b.Experiment
		}
		return a.Currency < b.Currency
	})
	return out
}

// KST is the day boundary settlements use.
var KST = time.FixedZone("KST", 9*60*60)

// Day returns [00:00, next 00:00) KST of the day t falls on.
func Day(t time.Time) (time.Time, time.Time) {
	t = t.In(KST)
	start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, KST)
	return start, start.AddDate(0, 0, 1)
}
