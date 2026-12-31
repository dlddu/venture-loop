// Package approvals is venture-loop's owner console: the approval page where
// the owner answers requests that move money over a limit (a product price
// above the policy's approval_above), and the console at / (write switch,
// agent runs, settlement, recent requests, emergency pause).
//
// It runs on its own port. The only way in from outside is an IngressRoute
// behind Authelia (Traefik forward-auth), which sets Remote-User; a network
// policy lets only Traefik reach the port, so nothing inside the cluster (an
// agent, an experiment) can reach it and claim to be the owner.
package approvals

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dlddu/venture-loop/internal/dev"
	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/instructions"
	"github.com/dlddu/venture-loop/internal/questions"
	"github.com/dlddu/venture-loop/internal/runs"
)

// Handler serves GET /approvals and POST /approvals/{id}.
type Handler struct {
	gw           *gateway.Gateway
	key          []byte // signs the per-request form token; new on every start
	mux          *http.ServeMux
	runs         *runs.Runner
	dev          *dev.Runner
	questions    *questions.Desk
	instructions *instructions.Desk
	experiments  *ExperimentSource
	reviews      *ReviewSource
	version      string
}

// WithVersion shows the running version on the console.
func (h *Handler) WithVersion(v string) *Handler {
	h.version = v
	return h
}

// New builds the page.
func New(gw *gateway.Gateway) *Handler {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	h := &Handler{gw: gw, key: key, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /approvals", h.list)
	h.mux.HandleFunc("POST /approvals/{id}", h.decide)
	h.routeConsole()
	h.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	if r.URL.Path != "/healthz" && user(r) == "" {
		http.Error(w, "login required", http.StatusUnauthorized)
		return
	}
	h.mux.ServeHTTP(w, r)
}

// user is who Authelia says is calling.
func user(r *http.Request) string { return strings.TrimSpace(r.Header.Get("Remote-User")) }

func (h *Handler) token(u string, id int64) string {
	m := hmac.New(sha256.New, h.key)
	m.Write([]byte(u + "|" + strconv.FormatInt(id, 10)))
	return hex.EncodeToString(m.Sum(nil))
}

type row struct {
	gateway.Pending
	Params string
	Token  string
}

var page = template.Must(template.New("p").Funcs(template.FuncMap{
	"kst": func(t time.Time) string { return t.In(time.FixedZone("KST", 9*3600)).Format("2006-01-02 15:04") },
}).Parse(`<!doctype html>
<html lang="ko"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>venture-loop 승인</title>
<style>
body{font:16px/1.5 system-ui,sans-serif;max-width:40rem;margin:1.5rem auto;padding:0 1rem;color:#1c1c1c}
.card{border:1px solid #ddd;border-radius:.5rem;padding:1rem;margin:1rem 0}
.meta{color:#555;font-size:.9rem} pre{white-space:pre-wrap;word-break:break-all;background:#f6f6f6;padding:.5rem;border-radius:.3rem;font-size:.85rem}
button{font-size:1rem;padding:.5rem 1rem;border-radius:.4rem;border:1px solid #1c1c1c;margin-right:.5rem}
.ok{background:#1c1c1c;color:#fff} .msg{background:#eef6ee;padding:.6rem;border-radius:.4rem}
input[type=text]{width:100%;padding:.4rem;margin:.4rem 0;box-sizing:border-box}
</style></head><body>
<p><a href="/">← 운영 화면</a></p>
<h1>승인 대기</h1>
<p class="meta">{{.User}} 로 로그인. 승인하면 그 시점의 쓰기 스위치와 정책으로 다시 확인한 뒤 실행된다.</p>
{{if .Msg}}<p class="msg">{{.Msg}}</p>{{end}}
{{range .Rows}}<div class="card">
<b>#{{.ID}} {{.Request.Action}}</b> · 실험 {{.Request.Experiment}} · 금액 {{.Request.Amount}}
<div class="meta">{{kst .Time}} · 에이전트 {{.Request.Agent}} · 판정 {{.Rule}}{{if .Route}} · {{.Route}}{{end}}</div>
<p>{{.Request.Reason}}</p>
<pre>{{.Params}}</pre>
<form method="post" action="/approvals/{{.ID}}">
<input type="hidden" name="token" value="{{.Token}}">
<input type="text" name="reason" placeholder="메모(선택)">
<button class="ok" name="decision" value="approve">승인</button><button name="decision" value="reject">거절</button>
</form></div>
{{else}}<p>기다리는 요청이 없다.</p>{{end}}
</body></html>`))

func (h *Handler) render(w http.ResponseWriter, u, msg string) {
	var rows []row
	for _, p := range h.gw.Pending() {
		params := string(p.Request.Params)
		var v any
		if json.Unmarshal(p.Request.Params, &v) == nil {
			if b, err := json.MarshalIndent(v, "", "  "); err == nil {
				params = string(b)
			}
		}
		rows = append(rows, row{Pending: p, Params: params, Token: h.token(u, p.ID)})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.Execute(w, map[string]any{"User": u, "Rows": rows, "Msg": msg}); err != nil {
		slog.Error("approvals page", "error", err)
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) { h.render(w, user(r), "") }

func (h *Handler) decide(w http.ResponseWriter, r *http.Request) {
	u := user(r)
	// A form posted from another site carries that site's Origin.
	if o := r.Header.Get("Origin"); o != "" {
		if ou, err := url.Parse(o); err != nil || ou.Host != r.Host {
			http.Error(w, "cross-site request", http.StatusForbidden)
			return
		}
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || r.ParseForm() != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !hmac.Equal([]byte(r.PostForm.Get("token")), []byte(h.token(u, id))) {
		http.Error(w, "stale or forged form: reload the page", http.StatusForbidden)
		return
	}
	var approve bool
	switch r.PostForm.Get("decision") {
	case "approve":
		approve = true
	case "reject":
	default:
		http.Error(w, "decision must be approve or reject", http.StatusBadRequest)
		return
	}
	reason := strings.TrimSpace(r.PostForm.Get("reason"))
	d, err := h.gw.DecideApproval(id, approve, "owner:"+u, reason)
	switch {
	case errors.Is(err, gateway.ErrNotPending):
		h.render(w, u, "#"+strconv.FormatInt(id, 10)+" 는 이미 결정되었다.")
	case err != nil:
		slog.Error("decide approval", "request", id, "error", err)
		http.Error(w, "not decided", http.StatusInternalServerError)
	default:
		slog.Warn("approval decided on the page", "request", id, "approved", approve, "by", u, "outcome", d.Outcome)
		msg := "#" + strconv.FormatInt(id, 10) + " 거절."
		if approve {
			msg = "#" + strconv.FormatInt(id, 10) + " 승인 → " + string(d.Verdict) + " / " + d.Outcome
			if d.Detail != "" {
				msg += " (" + d.Detail + ")"
			}
		}
		h.render(w, u, msg)
	}
}
