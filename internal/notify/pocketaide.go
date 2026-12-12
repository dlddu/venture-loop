// Package notify sends push notifications to the owner's phone through
// PocketAide (dlddu/pocket-aide).
//
// The gateway authenticates with a projected service account token whose
// audience is "pocket-aide". PocketAide accepts it only after the owner has
// registered `venture-loop/venture-loop` (namespace/service account) as a
// caller in the PocketAide app; until then every send is refused with 401,
// which is logged and never blocks a request.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// DefaultTokenFile is where the deployment mounts the projected token.
const DefaultTokenFile = "/var/run/secrets/pocket-aide/token"

// Requester is how PocketAide shows who asked for the notification.
const Requester = "venture-loop 행동 게이트웨이"

const (
	maxTitleRunes = 120 // PocketAide's own limit
	sendTimeout   = 20 * time.Second
)

// PocketAide posts notifications to PocketAide's external API.
type PocketAide struct {
	baseURL   string
	tokenFile string
	http      *http.Client
}

// NewPocketAide builds a client. The token file is read on every send because
// the kubelet rotates the projected token in place.
func NewPocketAide(baseURL, tokenFile string) *PocketAide {
	if tokenFile == "" {
		tokenFile = DefaultTokenFile
	}
	return &PocketAide{
		baseURL:   strings.TrimRight(baseURL, "/"),
		tokenFile: tokenFile,
		http:      &http.Client{Timeout: sendTimeout},
	}
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// Send posts one notification and returns how many devices APNs accepted.
func (p *PocketAide) Send(ctx context.Context, title, body string) (int, error) {
	raw, err := os.ReadFile(p.tokenFile)
	if err != nil {
		return 0, fmt.Errorf("pocket-aide token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return 0, fmt.Errorf("pocket-aide token %s is empty", p.tokenFile)
	}
	payload, _ := json.Marshal(map[string]string{
		"title":     truncate(strings.TrimSpace(title), maxTitleRunes),
		"body":      strings.TrimSpace(body),
		"requester": Requester,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/external/notifications", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("pocket-aide: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized {
			hint = " — register venture-loop/venture-loop as a caller in the PocketAide app"
		}
		return 0, fmt.Errorf("pocket-aide returned %d%s: %s", resp.StatusCode, hint, strings.TrimSpace(string(msg)))
	}
	var out struct {
		Devices int `json:"devices"`
		Sent    int `json:"sent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("pocket-aide: unreadable response: %w", err)
	}
	return out.Sent, nil
}

// Notifier adapts PocketAide to gateway.Notifier. Sends run in the background
// so a slow or failing PocketAide never holds up a gateway decision; every
// outcome is logged.
type Notifier struct {
	Client *PocketAide
	// ApprovalsURL is venture-loop's own approval page; a push about a
	// waiting request links to it.
	ApprovalsURL string
}

func (n Notifier) send(title, body string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
		defer cancel()
		sent, err := n.Client.Send(ctx, title, body)
		if err != nil {
			slog.Error("push notification failed", "title", title, "error", err)
			return
		}
		if sent == 0 {
			slog.Warn("push notification reached no device", "title", title)
			return
		}
		slog.Info("push notification sent", "title", title, "devices", sent)
	}()
}

// Push sends any other notification (agent run reports).
func (n Notifier) Push(title, body string) { n.send(title, body) }

// ApprovalRequested tells the owner a decision is waiting.
func (n Notifier) ApprovalRequested(d gateway.Decision, req gateway.Request) {
	body := fmt.Sprintf("요청 #%d · 행동 %s · 에이전트 %s", d.ID, req.Action, req.Agent)
	if req.Experiment != "" {
		body += " · 실험 " + req.Experiment
	}
	if req.Amount > 0 {
		body += fmt.Sprintf(" · 금액 %d", req.Amount)
	}
	body += "\n사유: " + req.Reason
	if n.ApprovalsURL != "" {
		body += "\n승인: " + n.ApprovalsURL
	}
	n.send("승인 필요: "+req.Action, body)
}

// AgentChanged tells the owner an agent token was issued or revoked.
func (n Notifier) AgentChanged(op, name, by, reason string) {
	title := "에이전트 토큰 발급: " + name
	if op == "revoke" {
		title = "에이전트 토큰 폐기: " + name
	}
	n.send(title, fmt.Sprintf("변경: %s\n사유: %s", by, reason))
}

// WritesChanged tells the owner the write switch moved.
func (n Notifier) WritesChanged(enabled bool, by, reason string) {
	state := "꺼짐"
	if enabled {
		state = "켜짐"
	}
	n.send("쓰기 스위치 "+state, fmt.Sprintf("변경: %s\n사유: %s", by, reason))
}

// Approver opens PocketAide approvals (/api/external/approvals) for requests
// the policy sends to a person. PocketAide pushes the approval itself and the
// owner answers it in the app; the gateway polls for the answer.
type Approver struct {
	Client *PocketAide
	// Timeout is how long PocketAide keeps an approval open before EXPIRED.
	Timeout time.Duration
}

func (a Approver) do(ctx context.Context, method, path string, body any) (id, status string, err error) {
	raw, err := os.ReadFile(a.Client.tokenFile)
	if err != nil {
		return "", "", fmt.Errorf("pocket-aide token: %w", err)
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.Client.baseURL+path, rd)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(raw)))
	resp, err := a.Client.http.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("pocket-aide: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", "", fmt.Errorf("pocket-aide %s %s returned %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", fmt.Errorf("pocket-aide: unreadable response: %w", err)
	}
	return out.ID, out.Status, nil
}

// Request implements gateway.Approver.
func (a Approver) Request(ctx context.Context, d gateway.Decision, req gateway.Request) (string, string, error) {
	params := string(req.Params)
	if len(params) > 1500 {
		params = params[:1500] + "…"
	}
	text := fmt.Sprintf("venture-loop 요청 #%d\n행동: %s\n실험: %s\n에이전트: %s\n금액: %d\n판정 사유: %s\n요청 사유: %s\n파라미터: %s",
		d.ID, req.Action, req.Experiment, req.Agent, req.Amount, d.Reason, req.Reason, params)
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 24 * time.Hour
	}
	id, status, err := a.do(ctx, http.MethodPost, "/api/external/approvals", map[string]any{
		"externalId":     fmt.Sprintf("venture-loop-%d-%d", d.ID, time.Now().UnixNano()),
		"context":        text,
		"requesterName":  Requester,
		"timeoutSeconds": int(timeout / time.Second),
		"reason":         truncate(req.Reason, 500),
	})
	if err == nil && id == "" {
		err = fmt.Errorf("pocket-aide: approval created without an id")
	}
	return id, status, err
}

// Status implements gateway.Approver.
func (a Approver) Status(ctx context.Context, id string) (string, error) {
	_, status, err := a.do(ctx, http.MethodGet, "/api/external/approvals/"+url.PathEscape(id), nil)
	return status, err
}
