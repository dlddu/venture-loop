package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

var webhookKey = []byte("0123456789abcdef0123456789abcdef")
var webhookSecret = "whsec_" + base64.StdEncoding.EncodeToString(webhookKey)

func postWebhook(t *testing.T, url, id, body string, at time.Time) int {
	t.Helper()
	ts := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, webhookKey)
	mac.Write([]byte(id + "." + ts + "." + body))
	req, _ := http.NewRequest(http.MethodPost, url+"/webhooks/polar", strings.NewReader(body))
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestPolarWebhookToSettlement(t *testing.T) {
	srv, _ := newServer(t, Config{AdminToken: adminToken, PolarWebhookSecret: func() string { return webhookSecret }})
	at := time.Now()
	paid := `{"type":"order.paid","data":{"id":"o1","currency":"usd","net_amount":1000,"total_amount":1000,"platform_fee_amount":90,"platform_fee_currency":"usd","product":{"name":"p","metadata":{"experiment":"exp-a"}}}}`

	if c := postWebhook(t, srv.URL, "evt_1", paid, at); c != http.StatusOK {
		t.Fatalf("paid: %d", c)
	}
	if c := postWebhook(t, srv.URL, "evt_1", paid, at); c != http.StatusOK {
		t.Fatalf("retry: %d", c) // a retry is acknowledged but not counted twice
	}
	if c := postWebhook(t, srv.URL, "evt_2", `{"type":"customer.created","data":{}}`, at); c != http.StatusAccepted {
		t.Fatalf("non-order: %d", c)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/admin/settlement", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var rep struct {
		Lines []struct {
			Experiment string `json:"experiment"`
			Orders     int    `json:"orders"`
			Revenue    int64  `json:"revenue"`
			NetProfit  int64  `json:"net_profit"`
		} `json:"lines"`
	}
	json.NewDecoder(resp.Body).Decode(&rep)
	if len(rep.Lines) != 1 || rep.Lines[0].Experiment != "exp-a" || rep.Lines[0].Orders != 1 || rep.Lines[0].Revenue != 1000 || rep.Lines[0].NetProfit != 1000-90 {
		t.Fatalf("settlement: %+v", rep.Lines)
	}
}

func TestPolarWebhookRefusals(t *testing.T) {
	off, _ := newServer(t, Config{})
	if c := postWebhook(t, off.URL, "e", `{}`, time.Now()); c != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured: %d", c)
	}
	on, l := newServer(t, Config{PolarWebhookSecret: func() string { return "whsec_" + base64.StdEncoding.EncodeToString([]byte("another-key")) }})
	if c := postWebhook(t, on.URL, "e", `{"type":"order.paid","data":{}}`, time.Now()); c != http.StatusUnauthorized {
		t.Fatalf("wrong secret: %d", c)
	}
	if n := len(l.Entries()); n != 0 {
		t.Fatalf("a refused webhook must not reach the ledger, got %d entries", n)
	}
}
