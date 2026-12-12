package server

import (
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/payments"
	"github.com/dlddu/venture-loop/internal/settle"
)

// now is replaced in tests.
var now = time.Now

// webhook results since start, for /metrics.
var webhooks = struct {
	sync.Mutex
	n map[string]int64
}{n: map[string]int64{}}

func countWebhook(result string) {
	webhooks.Lock()
	webhooks.n[result]++
	webhooks.Unlock()
}

// WebhookCounts returns how many Polar webhooks ended each way since start.
func WebhookCounts() map[string]int64 {
	webhooks.Lock()
	defer webhooks.Unlock()
	out := make(map[string]int64, len(webhooks.n))
	for k, v := range webhooks.n {
		out[k] = v
	}
	return out
}

func (s *Server) polarWebhook(w http.ResponseWriter, r *http.Request) {
	secret := ""
	if s.cfg.PolarWebhookSecret != nil {
		secret = s.cfg.PolarWebhookSecret()
	}
	if secret == "" {
		countWebhook("unconfigured")
		http.Error(w, "receiver is not configured", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		countWebhook("too_large")
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	id, err := payments.Verify(secret, r.Header, body, now())
	if err != nil {
		countWebhook("bad_signature")
		slog.Warn("polar webhook refused", "error", err, "remote", r.RemoteAddr)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	evt, isOrder, err := payments.Parse(body)
	if err != nil {
		countWebhook("unreadable")
		http.Error(w, "unreadable event", http.StatusBadRequest)
		return
	}
	if !isOrder {
		countWebhook("ignored")
		w.WriteHeader(http.StatusAccepted) // not money: acknowledged, not recorded
		return
	}
	o := evt.Data
	rec := settle.PaymentRecord{
		WebhookID: id, Type: evt.Type, OrderID: o.ID, Experiment: o.Experiment(), Currency: o.Currency,
		NetAmount: o.NetAmount, TotalAmount: o.TotalAmount, TaxAmount: o.TaxAmount, RefundedAmount: o.RefundedAmount,
		BillingReason: o.BillingReason, ProductID: o.ProductID,
		PlatformFee: o.PlatformFeeAmount, PlatformFeeCur: o.PlatformFeeCurrency,
	}
	if o.Product != nil {
		rec.ProductName = o.Product.Name
	}
	recorded, err := s.gw.RecordPayment(rec)
	if err != nil {
		// 5xx makes Polar retry; the webhook id keeps the retry from double counting.
		countWebhook("error")
		slog.Error("polar webhook not recorded", "error", err, "webhook_id", id)
		http.Error(w, "not recorded", http.StatusInternalServerError)
		return
	}
	if recorded {
		countWebhook("recorded")
	} else {
		countWebhook("duplicate")
	}
	slog.Info("polar webhook", "webhook_id", id, "type", evt.Type, "order", o.ID, "experiment", rec.Experiment, "recorded", recorded)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) getSettlement(w http.ResponseWriter, r *http.Request) {
	day := now()
	if v := r.URL.Query().Get("date"); v != "" {
		t, err := time.ParseInLocation("2006-01-02", v, settle.KST)
		if err != nil {
			http.Error(w, "date must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		day = t
	}
	from, to := settle.Day(day)
	writeJSON(w, http.StatusOK, s.gw.Settle(from, to))
}
