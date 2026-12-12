package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func sign(key []byte, id string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func headers(id string, ts int64, sig string) http.Header {
	h := http.Header{}
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", strconv.FormatInt(ts, 10))
	h.Set("webhook-signature", sig)
	return h
}

var body = []byte(`{"type":"order.paid","data":{"id":"o1","currency":"usd","net_amount":1000,"total_amount":1100,"metadata":{},"product":{"name":"p","metadata":{"experiment":"exp-a"}}}}`)

func TestVerifyNewScheme(t *testing.T) {
	raw := []byte("0123456789abcdef0123456789abcdef")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(raw)
	now := time.Unix(1_800_000_000, 0)
	id, err := Verify(secret, headers("evt_1", now.Unix(), "v1,bogus "+sign(raw, "evt_1", now.Unix(), body)), body, now)
	if err != nil || id != "evt_1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
}

func TestVerifyOldScheme(t *testing.T) {
	secret := "whsec_not-really-base64!"
	now := time.Unix(1_800_000_000, 0)
	if _, err := Verify(secret, headers("evt_2", now.Unix(), sign([]byte(secret), "evt_2", now.Unix(), body)), body, now); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRefusals(t *testing.T) {
	raw := []byte("k")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(raw)
	now := time.Unix(1_800_000_000, 0)
	good := sign(raw, "evt", now.Unix(), body)
	cases := map[string]struct {
		h    http.Header
		body []byte
		want error
	}{
		"tampered": {headers("evt", now.Unix(), good), []byte(`{"type":"order.paid","data":{"net_amount":9}}`), ErrBadSignature},
		"stale":    {headers("evt", now.Add(-6*time.Minute).Unix(), sign(raw, "evt", now.Add(-6*time.Minute).Unix(), body)), body, ErrStale},
		"missing":  {http.Header{}, body, ErrMissingHeaders},
	}
	for name, c := range cases {
		if _, err := Verify(secret, c.h, c.body, now); !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", name, c.want, err)
		}
	}
}

func TestParseAndExperiment(t *testing.T) {
	e, ok, err := Parse(body)
	if err != nil || !ok || e.Data.NetAmount != 1000 || e.Data.Experiment() != "exp-a" {
		t.Fatalf("e=%+v ok=%v err=%v", e, ok, err)
	}
	if _, ok, _ := Parse([]byte(`{"type":"customer.created","data":{}}`)); ok {
		t.Fatal("non-order events must be skipped")
	}
	if (Order{}).Experiment() != Unassigned {
		t.Fatal("an order with no experiment is unassigned")
	}
}
