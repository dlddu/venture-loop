package polar

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/policy"
)

type call struct {
	Method, Path, Auth string
	Body               map[string]any
}

// fakePolar records calls and answers like the Polar API.
func fakePolar(t *testing.T) (*httptest.Server, *[]call) {
	t.Helper()
	var mu sync.Mutex
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, call{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/products/":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"prod-1","name":"`+body["name"].(string)+`"}`)
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/products/"):
			io.WriteString(w, `{"id":"prod-1","name":"renamed"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout-links/":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"link-1","url":"https://sandbox.polar.sh/checkout/link-1"}`)
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func setup(t *testing.T, base string) (*gateway.Gateway, *ledger.Ledger, string) {
	t.Helper()
	pol, err := policy.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(pol, l, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	Register(g, &Client{BaseURL: base, Token: func() string { return "polar_oat_test" }}, LoadProducts(g.Results()))
	if err := g.SetWrites(true, "test", "test"); err != nil {
		t.Fatal(err)
	}
	return g, l, path
}

func ask(t *testing.T, g *gateway.Gateway, action, exp, params string) gateway.Decision {
	t.Helper()
	d, err := g.Handle(gateway.Request{Agent: "ops", Action: action, Experiment: exp, Reason: "test", Params: json.RawMessage(params)})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestProductLifecycle(t *testing.T) {
	srv, calls := fakePolar(t)
	g, _, _ := setup(t, srv.URL)

	d := ask(t, g, ActionProductCreate, "exp-a", `{"name":"Test product","price_amount":900}`)
	if d.Verdict != gateway.VerdictAllow || d.Outcome != gateway.OutcomeDone {
		t.Fatalf("create: %+v", d)
	}
	var res productResult
	json.Unmarshal(d.Result, &res)
	if res.ProductID != "prod-1" || res.Experiment != "exp-a" {
		t.Fatalf("create result: %s", d.Result)
	}
	c := (*calls)[0]
	if c.Auth != "Bearer polar_oat_test" || c.Body["recurring_interval"] != nil {
		t.Fatalf("create call: %+v", c)
	}
	meta := c.Body["metadata"].(map[string]any)
	if meta["experiment"] != "exp-a" {
		t.Fatalf("the gateway must stamp the experiment: %+v", meta)
	}
	price := c.Body["prices"].([]any)[0].(map[string]any)
	if price["price_amount"].(float64) != 900 || price["price_currency"] != "usd" || price["amount_type"] != "fixed" {
		t.Fatalf("price: %+v", price)
	}

	if d := ask(t, g, ActionProductUpdate, "exp-a", `{"product_id":"prod-1","price_amount":1200}`); d.Outcome != gateway.OutcomeDone {
		t.Fatalf("update: %+v", d)
	}
	d = ask(t, g, ActionCheckoutLink, "exp-a", `{"product_id":"prod-1"}`)
	if d.Outcome != gateway.OutcomeDone || !strings.Contains(string(d.Result), "https://sandbox.polar.sh/checkout/link-1") {
		t.Fatalf("checkout link: %+v %s", d, d.Result)
	}
	if body := (*calls)[2].Body; body["payment_processor"] != "stripe" || body["metadata"].(map[string]any)["experiment"] != "exp-a" {
		t.Fatalf("checkout call: %+v", body)
	}
	if d := ask(t, g, ActionProductArchive, "exp-a", `{"product_id":"prod-1"}`); d.Outcome != gateway.OutcomeDone {
		t.Fatalf("archive: %+v", d)
	}
	if b := (*calls)[3].Body; b["is_archived"] != true {
		t.Fatalf("archive call: %+v", b)
	}
}

func TestOnlyOwnProducts(t *testing.T) {
	srv, calls := fakePolar(t)
	g, _, _ := setup(t, srv.URL)
	ask(t, g, ActionProductCreate, "exp-a", `{"name":"Test product","price_amount":900}`)

	for _, tc := range []struct{ exp, id string }{{"exp-b", "prod-1"}, {"exp-a", "made-by-hand"}} {
		d := ask(t, g, ActionProductArchive, tc.exp, `{"product_id":"`+tc.id+`"}`)
		if d.Outcome != gateway.OutcomeFailed {
			t.Fatalf("%s/%s must fail: %+v", tc.exp, tc.id, d)
		}
	}
	if len(*calls) != 1 {
		t.Fatalf("refused requests must not reach Polar, got %d calls", len(*calls))
	}
}

func TestPriceAboveApprovalLimitWaitsForAPerson(t *testing.T) {
	srv, calls := fakePolar(t)
	g, _, _ := setup(t, srv.URL)
	// the agent claims amount 0, the gateway reads the price from params
	d, err := g.Handle(gateway.Request{Agent: "ops", Action: ActionProductCreate, Experiment: "exp-a", Reason: "test", Amount: 0,
		Params: json.RawMessage(`{"name":"Pricey","price_amount":5001}`)})
	if err != nil {
		t.Fatal(err)
	}
	if d.Verdict != gateway.VerdictApproval || d.Reason != gateway.ReasonOverApproval {
		t.Fatalf("want approval/over_approval_limit, got %+v", d)
	}
	if d := ask(t, g, ActionProductCreate, "exp-a", `{"name":"Exactly fifty","price_amount":5000}`); d.Verdict != gateway.VerdictAllow {
		t.Fatalf("5000 is allowed: %+v", d)
	}
	if len(*calls) != 1 {
		t.Fatalf("only the allowed one reaches Polar, got %d", len(*calls))
	}
}

func TestInvalidParamsAreRefused(t *testing.T) {
	srv, calls := fakePolar(t)
	g, _, _ := setup(t, srv.URL)
	for _, tc := range []struct{ exp, params string }{
		{"", `{"name":"No experiment","price_amount":100}`},
		{"exp-a", `{"name":"No price"}`},
		{"exp-a", `{"name":"Euro","price_amount":100,"price_currency":"eur"}`},
		{"exp-a", `{"name":"x","price_amount":100}`},
		{"exp-a", `{"name":"Extra","price_amount":100,"recurring_interval":"month"}`},
	} {
		d := ask(t, g, ActionProductCreate, tc.exp, tc.params)
		if d.Verdict != gateway.VerdictDeny || d.Reason != gateway.ReasonInvalidParams {
			t.Fatalf("%s: want deny/invalid_params, got %+v", tc.params, d)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("nothing should reach Polar, got %d", len(*calls))
	}
}

func TestWritesOffBlocksProducts(t *testing.T) {
	srv, calls := fakePolar(t)
	g, _, _ := setup(t, srv.URL)
	g.SetWrites(false, "test", "test")
	if d := ask(t, g, ActionProductCreate, "exp-a", `{"name":"Test product","price_amount":100}`); d.Reason != gateway.ReasonWritesDisabled {
		t.Fatalf("%+v", d)
	}
	if len(*calls) != 0 {
		t.Fatal("must not reach Polar")
	}
}

func TestOwnershipSurvivesRestart(t *testing.T) {
	srv, _ := fakePolar(t)
	g, l, path := setup(t, srv.URL)
	ask(t, g, ActionProductCreate, "exp-a", `{"name":"Test product","price_amount":100}`)
	l.Close()

	l2, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	pol, _ := policy.Load()
	g2, _ := gateway.New(pol, l2, nil, false)
	Register(g2, &Client{BaseURL: srv.URL, Token: func() string { return "t" }}, LoadProducts(g2.Results()))
	if d := ask(t, g2, ActionCheckoutLink, "exp-a", `{"product_id":"prod-1"}`); d.Outcome != gateway.OutcomeDone {
		t.Fatalf("after restart: %+v", d)
	}
}

func TestPolarErrorIsRecorded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"detail":"insufficient scope"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	g, l, _ := setup(t, srv.URL)
	d := ask(t, g, ActionProductCreate, "exp-a", `{"name":"Test product","price_amount":100}`)
	if d.Outcome != gateway.OutcomeFailed || !strings.Contains(d.Detail, "403") {
		t.Fatalf("%+v", d)
	}
	last := l.Entries()[len(l.Entries())-1]
	var r gateway.ActionResult
	json.Unmarshal(last.Data, &r)
	if last.Type != gateway.EntryActionResult || r.OK || !strings.Contains(r.Error, "403") {
		t.Fatalf("result line: %s %s", last.Type, last.Data)
	}
}
