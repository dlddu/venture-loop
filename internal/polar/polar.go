// Package polar carries out the gateway's Polar actions: making, changing and
// archiving an experiment's products, and making checkout links for them.
//
// Agents never hold the Polar token. They ask the gateway, the policy decides,
// and only then does this package call the Polar API with the organization
// token. Every product it makes is stamped with the experiment that asked, and
// it only touches products that the gateway itself made for that same
// experiment (it remembers them from the ledger), so one experiment cannot
// change another's products or ones a person made by hand.
package polar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// Action names, as in policy/actions.json.
const (
	ActionProductCreate  = "product.create"
	ActionProductUpdate  = "product.update"
	ActionProductArchive = "product.archive"
	ActionCheckoutLink   = "checkout_link.create"
)

// Sandbox is the default API: production is a deliberate change in Git.
const Sandbox = "https://sandbox-api.polar.sh"

// Client calls the Polar API.
type Client struct {
	BaseURL string
	// Token returns the organization access token; read on every call so a
	// rotated token applies without a restart.
	Token func() string
	HTTP  *http.Client
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	token := ""
	if c.Token != nil {
		token = c.Token()
	}
	if token == "" {
		return errors.New("polar: access token is not configured")
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("polar: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("polar: %s %s: %d %s", method, path, resp.StatusCode, msg)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("polar: %s %s: unreadable answer: %w", method, path, err)
		}
	}
	return nil
}

// Products remembers which experiment owns each product the gateway made.
type Products struct {
	mu    sync.Mutex
	owner map[string]string
}

// LoadProducts rebuilds ownership from the gateway's recorded results.
func LoadProducts(results []gateway.ActionResult) *Products {
	p := &Products{owner: map[string]string{}}
	for _, r := range results {
		if r.Action != ActionProductCreate || !r.OK {
			continue
		}
		var out productResult
		if json.Unmarshal(r.Result, &out) == nil && out.ProductID != "" {
			p.owner[out.ProductID] = out.Experiment
		}
	}
	return p
}

func (p *Products) add(id, experiment string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.owner[id] = experiment
}

// check refuses a product the gateway did not make for this experiment.
func (p *Products) check(id, experiment string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, ok := p.owner[id]
	if !ok {
		return fmt.Errorf("product %s was not made through the gateway", id)
	}
	if owner != experiment {
		return fmt.Errorf("product %s belongs to experiment %q", id, owner)
	}
	return nil
}

// Register adds the four Polar executors to g.
func Register(g *gateway.Gateway, c *Client, p *Products) {
	g.Register(ActionProductCreate, productCreate{c, p})
	g.Register(ActionProductUpdate, productUpdate{c, p})
	g.Register(ActionProductArchive, productArchive{c, p})
	g.Register(ActionCheckoutLink, checkoutLink{c, p})
}

var experimentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

func needExperiment(req gateway.Request) error {
	if !experimentName.MatchString(req.Experiment) {
		return errors.New("experiment is required: lowercase letters, digits and -, at most 40")
	}
	return nil
}

func params(req gateway.Request, v any) error {
	if len(req.Params) == 0 {
		return errors.New("params are required")
	}
	dec := json.NewDecoder(bytes.NewReader(req.Params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("params: %w", err)
	}
	return nil
}

// Prices are USD only for now: the policy's approval limit for products is in
// USD cents, and a price in another currency would slip past it.
func checkPrice(amount *int64, currency string) error {
	if amount == nil {
		return nil
	}
	if *amount < 0 {
		return errors.New("price_amount must not be negative")
	}
	if currency != "" && !strings.EqualFold(currency, "usd") {
		return errors.New("price_currency must be usd")
	}
	return nil
}

func checkName(name string, required bool) error {
	n := len([]rune(name))
	if name == "" && !required {
		return nil
	}
	if n < 3 || n > 64 {
		return errors.New("name must be 3 to 64 characters")
	}
	return nil
}

type fixedPrice struct {
	AmountType    string `json:"amount_type"`
	PriceAmount   int64  `json:"price_amount"`
	PriceCurrency string `json:"price_currency"`
}

func usd(amount int64) []fixedPrice {
	return []fixedPrice{{AmountType: "fixed", PriceAmount: amount, PriceCurrency: "usd"}}
}

type productResult struct {
	ProductID  string `json:"product_id"`
	Experiment string `json:"experiment"`
	Name       string `json:"name,omitempty"`
	Price      *int64 `json:"price_amount,omitempty"`
	Archived   bool   `json:"archived,omitempty"`
}

type polarProduct struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// product.create: {"name", "description"?, "price_amount"}
type productCreate struct {
	c *Client
	p *Products
}

type createParams struct {
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	PriceAmount   *int64 `json:"price_amount"`
	PriceCurrency string `json:"price_currency,omitempty"`
}

func (x productCreate) read(req gateway.Request) (createParams, error) {
	var p createParams
	if err := needExperiment(req); err != nil {
		return p, err
	}
	if err := params(req, &p); err != nil {
		return p, err
	}
	if err := checkName(p.Name, true); err != nil {
		return p, err
	}
	if p.PriceAmount == nil {
		return p, errors.New("price_amount is required (USD cents)")
	}
	return p, checkPrice(p.PriceAmount, p.PriceCurrency)
}

func (x productCreate) Amount(req gateway.Request) (int64, error) {
	p, err := x.read(req)
	if err != nil {
		return 0, err
	}
	return *p.PriceAmount, nil
}

func (x productCreate) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	p, err := x.read(req)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"name":               p.Name,
		"prices":             usd(*p.PriceAmount),
		"recurring_interval": nil,
		"metadata": map[string]any{
			"experiment":           req.Experiment,
			"venture_loop_request": id,
		},
	}
	if p.Description != "" {
		body["description"] = p.Description
	}
	var out polarProduct
	if err := x.c.do(ctx, http.MethodPost, "/v1/products/", body, &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		return nil, errors.New("polar: product created without an id")
	}
	x.p.add(out.ID, req.Experiment)
	return json.Marshal(productResult{ProductID: out.ID, Experiment: req.Experiment, Name: out.Name, Price: p.PriceAmount})
}

// product.update: {"product_id", "name"?, "description"?, "price_amount"?}
type productUpdate struct {
	c *Client
	p *Products
}

type updateParams struct {
	ProductID     string  `json:"product_id"`
	Name          string  `json:"name,omitempty"`
	Description   *string `json:"description,omitempty"`
	PriceAmount   *int64  `json:"price_amount,omitempty"`
	PriceCurrency string  `json:"price_currency,omitempty"`
}

func (x productUpdate) read(req gateway.Request) (updateParams, error) {
	var p updateParams
	if err := needExperiment(req); err != nil {
		return p, err
	}
	if err := params(req, &p); err != nil {
		return p, err
	}
	if p.ProductID == "" {
		return p, errors.New("product_id is required")
	}
	if p.Name == "" && p.Description == nil && p.PriceAmount == nil {
		return p, errors.New("nothing to change: give name, description or price_amount")
	}
	if err := checkName(p.Name, false); err != nil {
		return p, err
	}
	return p, checkPrice(p.PriceAmount, p.PriceCurrency)
}

func (x productUpdate) Amount(req gateway.Request) (int64, error) {
	p, err := x.read(req)
	if err != nil {
		return 0, err
	}
	if p.PriceAmount == nil {
		return 0, nil
	}
	return *p.PriceAmount, nil
}

func (x productUpdate) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	p, err := x.read(req)
	if err != nil {
		return nil, err
	}
	if err := x.p.check(p.ProductID, req.Experiment); err != nil {
		return nil, err
	}
	body := map[string]any{}
	if p.Name != "" {
		body["name"] = p.Name
	}
	if p.Description != nil {
		body["description"] = *p.Description
	}
	if p.PriceAmount != nil {
		// The list replaces the product's prices: the old price stops being sold.
		body["prices"] = usd(*p.PriceAmount)
	}
	var out polarProduct
	if err := x.c.do(ctx, http.MethodPatch, "/v1/products/"+p.ProductID, body, &out); err != nil {
		return nil, err
	}
	return json.Marshal(productResult{ProductID: p.ProductID, Experiment: req.Experiment, Name: out.Name, Price: p.PriceAmount})
}

// product.archive: {"product_id"}
type productArchive struct {
	c *Client
	p *Products
}

type idParams struct {
	ProductID string `json:"product_id"`
}

func readID(req gateway.Request) (idParams, error) {
	var p idParams
	if err := needExperiment(req); err != nil {
		return p, err
	}
	if err := params(req, &p); err != nil {
		return p, err
	}
	if p.ProductID == "" {
		return p, errors.New("product_id is required")
	}
	return p, nil
}

func (x productArchive) Amount(req gateway.Request) (int64, error) {
	_, err := readID(req)
	return 0, err
}

func (x productArchive) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	p, err := readID(req)
	if err != nil {
		return nil, err
	}
	if err := x.p.check(p.ProductID, req.Experiment); err != nil {
		return nil, err
	}
	if err := x.c.do(ctx, http.MethodPatch, "/v1/products/"+p.ProductID, map[string]any{"is_archived": true}, nil); err != nil {
		return nil, err
	}
	return json.Marshal(productResult{ProductID: p.ProductID, Experiment: req.Experiment, Archived: true})
}

// checkout_link.create: {"product_id", "success_url"?}
type checkoutLink struct {
	c *Client
	p *Products
}

type linkParams struct {
	ProductID  string `json:"product_id"`
	SuccessURL string `json:"success_url,omitempty"`
}

func (x checkoutLink) read(req gateway.Request) (linkParams, error) {
	var p linkParams
	if err := needExperiment(req); err != nil {
		return p, err
	}
	if err := params(req, &p); err != nil {
		return p, err
	}
	if p.ProductID == "" {
		return p, errors.New("product_id is required")
	}
	if p.SuccessURL != "" && !strings.HasPrefix(p.SuccessURL, "https://") {
		return p, errors.New("success_url must be https")
	}
	return p, nil
}

func (x checkoutLink) Amount(req gateway.Request) (int64, error) {
	_, err := x.read(req)
	return 0, err
}

func (x checkoutLink) Execute(ctx context.Context, id int64, req gateway.Request) (json.RawMessage, error) {
	p, err := x.read(req)
	if err != nil {
		return nil, err
	}
	if err := x.p.check(p.ProductID, req.Experiment); err != nil {
		return nil, err
	}
	body := map[string]any{
		"payment_processor": "stripe",
		"products":          []string{p.ProductID},
		"metadata": map[string]any{
			"experiment":           req.Experiment,
			"venture_loop_request": id,
		},
	}
	if p.SuccessURL != "" {
		body["success_url"] = p.SuccessURL
	}
	var out struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := x.c.do(ctx, http.MethodPost, "/v1/checkout-links/", body, &out); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"checkout_link_id": out.ID, "url": out.URL, "product_id": p.ProductID, "experiment": req.Experiment})
}
