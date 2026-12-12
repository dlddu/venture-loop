package settle

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dlddu/venture-loop/internal/ledger"
)

func entry(t time.Time, typ string, v any) ledger.Entry {
	raw, _ := json.Marshal(v)
	return ledger.Entry{Time: t, Type: typ, Data: raw}
}

func TestCompute(t *testing.T) {
	from, to := Day(time.Date(2026, 12, 12, 10, 0, 0, 0, KST))
	in := from.Add(time.Hour)
	entries := []ledger.Entry{
		// Polar reported its fee: used as is
		entry(in, EntryPayment, PaymentRecord{Type: "order.paid", OrderID: "o1", Experiment: "exp-a", Currency: "USD", NetAmount: 1000, TotalAmount: 1100, PlatformFee: 95, PlatformFeeCur: "usd"}),
		entry(in, EntryPayment, PaymentRecord{Type: "order.paid", OrderID: "o2", Experiment: "exp-a", Currency: "usd", NetAmount: 500, TotalAmount: 500}),
		// two refund events for o1, Polar sends the running total
		entry(in, EntryPayment, PaymentRecord{Type: "order.refunded", OrderID: "o1", Experiment: "exp-a", Currency: "usd", RefundedAmount: 300}),
		entry(in, EntryPayment, PaymentRecord{Type: "order.refunded", OrderID: "o1", Experiment: "exp-a", Currency: "usd", RefundedAmount: 500}),
		entry(in, EntryCost, CostRecord{Experiment: "exp-a", Currency: "usd", Amount: 120, Kind: "ai_api"}),
		entry(in, EntryPayment, PaymentRecord{Type: "order.paid", OrderID: "o3", Experiment: "exp-b", Currency: "usd", NetAmount: 900, TotalAmount: 900, PlatformFee: 70, PlatformFeeCur: "eur"}),
		// outside the day
		entry(to.Add(time.Minute), EntryPayment, PaymentRecord{Type: "order.paid", OrderID: "o4", Experiment: "exp-a", Currency: "usd", NetAmount: 9999, TotalAmount: 9999}),
		entry(in, "action_request", map[string]string{"action": "x"}),
	}
	r := Compute(entries, from, to)
	if len(r.Lines) != 2 {
		t.Fatalf("lines: %+v", r.Lines)
	}
	a := r.Lines[0]
	// fees: o1 reported 95; o2 estimated 500*5% + 50 = 75
	want := Line{Experiment: "exp-a", Currency: "usd", Orders: 2, Revenue: 1500, Refunds: 500, Fees: 170, FeesEstimated: 1, Costs: 120, NetProfit: 1500 - 500 - 170 - 120}
	if a != want {
		t.Fatalf("exp-a:\n got %+v\nwant %+v", a, want)
	}
	// a fee in another currency can't be used: estimated, 900*5% + 50 = 95
	if b := r.Lines[1]; b.Experiment != "exp-b" || b.Fees != 95 || b.FeesEstimated != 1 || b.NetProfit != 900-95 {
		t.Fatalf("exp-b: %+v", b)
	}
}

func TestDay(t *testing.T) {
	// 2026-12-11 23:30 UTC is 2026-12-12 08:30 KST
	from, to := Day(time.Date(2026, 12, 11, 23, 30, 0, 0, time.UTC))
	if from.Format("2006-01-02T15:04") != "2026-12-12T00:00" || to.Sub(from) != 24*time.Hour {
		t.Fatalf("from=%v to=%v", from, to)
	}
}
