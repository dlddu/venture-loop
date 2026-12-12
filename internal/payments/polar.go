// Package payments reads Polar (merchant of record) webhooks.
//
// Polar signs every delivery the Standard Webhooks way: three headers
// (webhook-id, webhook-timestamp, webhook-signature) and a signature of
// "v1," + base64(HMAC-SHA256(key, id + "." + timestamp + "." + raw body)).
// The key depends on when the endpoint's secret was made, so both are tried,
// as Polar's own SDKs do:
//   - secrets made on or after 2026-09-08: the base64 part after "whsec_"
//   - older secrets: the UTF-8 bytes of the whole "whsec_..." string
package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Tolerance is how far a delivery's timestamp may be from our clock.
const Tolerance = 5 * time.Minute

// Errors a delivery can be refused with.
var (
	ErrMissingHeaders = errors.New("payments: missing webhook-id, webhook-timestamp or webhook-signature")
	ErrStale          = errors.New("payments: webhook timestamp is outside the tolerance")
	ErrBadSignature   = errors.New("payments: no signature matches")
)

func keys(secret string) [][]byte {
	out := [][]byte{[]byte(secret)}
	if rest, ok := strings.CutPrefix(secret, "whsec_"); ok {
		if k, err := base64.StdEncoding.DecodeString(rest); err == nil {
			out = append([][]byte{k}, out...)
		}
	}
	return out
}

// Verify checks a delivery against the endpoint secret and returns its id.
func Verify(secret string, h http.Header, body []byte, now time.Time) (string, error) {
	id, ts, sigs := h.Get("webhook-id"), h.Get("webhook-timestamp"), h.Get("webhook-signature")
	if id == "" || ts == "" || sigs == "" {
		return "", ErrMissingHeaders
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return "", ErrStale
	}
	if d := now.Sub(time.Unix(sec, 0)); d > Tolerance || d < -Tolerance {
		return "", ErrStale
	}
	signed := []byte(id + "." + ts + ".")
	signed = append(signed, body...)
	for _, key := range keys(secret) {
		mac := hmac.New(sha256.New, key)
		mac.Write(signed)
		want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		for _, s := range strings.Fields(sigs) {
			v, sig, ok := strings.Cut(s, ",")
			if ok && v == "v1" && hmac.Equal([]byte(sig), []byte(want)) {
				return id, nil
			}
		}
	}
	return "", ErrBadSignature
}

// Order is the part of Polar's Order object the ledger keeps. Amounts are in
// the currency's minor unit (cents).
type Order struct {
	ID             string    `json:"id"`
	CreatedAt      time.Time `json:"created_at"`
	Currency       string    `json:"currency"`
	SubtotalAmount int64     `json:"subtotal_amount"`
	DiscountAmount int64     `json:"discount_amount"`
	NetAmount      int64     `json:"net_amount"`
	TaxAmount      int64     `json:"tax_amount"`
	TotalAmount    int64     `json:"total_amount"`
	RefundedAmount int64     `json:"refunded_amount"`
	// Polar's own fee on this order (API version 2026-10). Zero or absent
	// when Polar has not reported it; settlement then estimates the fee.
	PlatformFeeAmount   int64          `json:"platform_fee_amount"`
	PlatformFeeCurrency string         `json:"platform_fee_currency"`
	BillingReason       string         `json:"billing_reason"`
	ProductID           string         `json:"product_id"`
	Metadata            map[string]any `json:"metadata"`
	Product             *struct {
		Name     string         `json:"name"`
		Metadata map[string]any `json:"metadata"`
	} `json:"product"`
}

// Event is one webhook delivery.
type Event struct {
	Type string `json:"type"`
	Data Order  `json:"data"`
}

// Unassigned is the experiment of a payment that names none.
const Unassigned = "unassigned"

// Experiment is the experiment an order belongs to: the order's metadata
// "experiment", else the product's, else Unassigned.
func (o Order) Experiment() string {
	for _, m := range []map[string]any{o.Metadata, productMeta(o)} {
		if v, ok := m["experiment"].(string); ok && v != "" {
			return v
		}
	}
	return Unassigned
}

func productMeta(o Order) map[string]any {
	if o.Product == nil {
		return nil
	}
	return o.Product.Metadata
}

// Parse decodes a verified delivery. Events other than orders return ok=false.
func Parse(body []byte) (Event, bool, error) {
	var e Event
	if err := json.Unmarshal(body, &e); err != nil {
		return Event{}, false, fmt.Errorf("payments: %w", err)
	}
	return e, strings.HasPrefix(e.Type, "order."), nil
}
