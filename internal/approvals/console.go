package approvals

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	"github.com/dlddu/venture-loop/internal/settle"
)

// WithQuestions adds the owner question desk.
func (h *Handler) WithQuestions(d *questions.Desk) *Handler {
	h.questions = d
	return h
}

// WithInstructions adds the owner's instructions to the agents (nil: no section).
func (h *Handler) WithInstructions(d *instructions.Desk) *Handler {
	h.instructions = d
	return h
}

// WithRuns adds the agent runner to the console (nil: runs are off).
func (h *Handler) WithRuns(r *runs.Runner) *Handler {
	h.runs = r
	return h
}

// WithDev adds the dev agent's recent runs to the console, read only (nil: no section).
func (h *Handler) WithDev(r *dev.Runner) *Handler {
	h.dev = r
	return h
}

func (h *Handler) routeConsole() {
	h.mux.HandleFunc("GET /{$}", h.console)
	h.mux.HandleFunc("POST /writes", h.postWrites)
	h.mux.HandleFunc("POST /runs", h.postRun)
	h.mux.HandleFunc("POST /pause", h.postPause)
	h.mux.HandleFunc("POST /questions/{id}", h.postAnswer)
	h.mux.HandleFunc("POST /instructions", h.postInstruction)
	h.mux.HandleFunc("POST /instructions/{id}/cancel", h.postCancelInstruction)
}

// sign makes the form token for one kind of action by one user.
func (h *Handler) sign(u, purpose string) string {
	m := hmac.New(sha256.New, h.key)
	m.Write([]byte(u + "|" + purpose))
	return hex.EncodeToString(m.Sum(nil))
}

// sameSite refuses a form posted from another site, and a missing or forged token.
func (h *Handler) checkForm(w http.ResponseWriter, r *http.Request, purpose string) bool {
	if o := r.Header.Get("Origin"); o != "" {
		if ou, err := url.Parse(o); err != nil || ou.Host != r.Host {
			http.Error(w, "cross-site request", http.StatusForbidden)
			return false
		}
	}
	if r.ParseForm() != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	if !hmac.Equal([]byte(r.PostForm.Get("token")), []byte(h.sign(user(r), purpose))) {
		http.Error(w, "stale or forged form: reload the page", http.StatusForbidden)
		return false
	}
	return true
}

var kst = time.FixedZone("KST", 9*3600)

var consolePage = template.Must(template.New("c").Funcs(template.FuncMap{
	"kst": func(t time.Time) string { return t.In(kst).Format("01-02 15:04") },
	"inc": func(i int) int { return i + 1 },
	"money": func(minor int64, cur string) string {
		return fmt.Sprintf("%.2f %s", float64(minor)/100, strings.ToUpper(cur))
	},
	"istate": func(s string) string {
		switch s {
		case instructions.StateProgress:
			return "진행 중"
		case instructions.StateDone:
			return "완료"
		case instructions.StateBlocked:
			return "못 함"
		case instructions.StateCancelled:
			return "취소"
		}
		return "대기"
	},
	"usd": func(v float64) string { return fmt.Sprintf("$%.2f", v) },
	"short": func(s string, n int) string {
		r := []rune(s)
		if len(r) <= n {
			return s
		}
		return string(r[:n]) + "…"
	},
}).Parse(`<!doctype html>
<html lang="ko"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>venture-loop</title>
<style>
body{font:15px/1.5 system-ui,sans-serif;max-width:46rem;margin:1rem auto;padding:0 1rem;color:#1c1c1c}
h1{font-size:1.4rem;margin:.2rem 0} h2{font-size:1.1rem;margin:1.6rem 0 .4rem;border-bottom:1px solid #ddd;padding-bottom:.2rem}
.meta{color:#666;font-size:.85rem} .msg{background:#eef6ee;padding:.6rem;border-radius:.4rem}
.state{display:inline-block;padding:.1rem .5rem;border-radius:.3rem;font-weight:600}
.on{background:#e3f4e3;color:#16601b} .off{background:#f6e3e3;color:#8a1c1c}
table{border-collapse:collapse;width:100%;font-size:.85rem} td,th{padding:.3rem .25rem;border-bottom:1px solid #eee;text-align:left;vertical-align:top}
details{border:1px solid #e4e4e4;border-radius:.4rem;padding:.4rem .6rem;margin:.4rem 0} summary{cursor:pointer}
pre{white-space:pre-wrap;word-break:break-word;font:inherit;margin:.4rem 0 0}
form{display:flex;gap:.4rem;flex-wrap:wrap;align-items:center;margin:.4rem 0}
input[type=text]{flex:1;min-width:8rem;padding:.35rem} textarea{width:100%;box-sizing:border-box;padding:.35rem;font:inherit} button{padding:.35rem .8rem;border-radius:.4rem;border:1px solid #1c1c1c;background:#fff}
.danger{border-color:#8a1c1c;color:#8a1c1c} .num{text-align:right;white-space:nowrap}
</style></head><body>
<h1>venture-loop</h1>
<p class="meta">{{.User}} · {{.Now}} KST · 버전 {{.Version}}</p>
{{if .Msg}}<p class="msg">{{.Msg}}</p>{{end}}

<h2>쓰기 스위치 <span class="state {{if .Writes}}on{{else}}off{{end}}">{{if .Writes}}켜짐{{else}}꺼짐{{end}}</span></h2>
{{if .Forced}}<p class="meta">WRITES_FORCE_DISABLED 로 고정되어 있다(배포 설정).</p>{{end}}
<form method="post" action="/writes">
<input type="hidden" name="token" value="{{.WritesToken}}"><input type="hidden" name="enabled" value="{{if .Writes}}false{{else}}true{{end}}">
<input type="text" name="reason" placeholder="사유(필수)" required>
<button class="{{if .Writes}}danger{{end}}">{{if .Writes}}끄기{{else}}켜기{{end}}</button></form>
<p class="meta">꺼지면 쓰기 행동은 모두 거부되고 실험 일시정지만 된다.</p>

<h2>실험 {{len .Experiments}}개</h2>
{{if .Experiments}}<table><tr><th>실험</th><th>상태</th><th class="num">30일 매출</th><th class="num">순이익</th></tr>
{{range .Experiments}}<tr><td>{{if .URL}}<a href="{{.URL}}" target="_blank" rel="noopener">{{.Name}}</a>{{else}}{{.Name}}{{end}}{{if .Hypothesis}}<div class="meta">{{short .Hypothesis 140}}</div>{{end}}</td>
<td><span class="state {{.StateClass}}">{{.State}}</span></td>
<td class="num">{{range .Lines}}{{money .Revenue .Currency}}<br>{{else}}—{{end}}</td><td class="num">{{range .Lines}}<b>{{money .NetProfit .Currency}}</b><br>{{else}}—{{end}}</td></tr>{{end}}</table>
{{else}}<p class="meta">{{if .ExperimentsOn}}실험이 없거나 목록을 불러오지 못했다.{{else}}목록 기능이 꺼져 있다.{{end}}</p>{{end}}

<h2>결정 대기 {{len .Open}}건</h2>
{{range .Open}}<details open><summary><b>#{{.ID}} {{.Title}}</b> <span class="meta">· {{.Agent}}{{if .Experiment}} · {{.Experiment}}{{end}} · 기한 {{kst .Deadline}}</span></summary>
<pre>{{.Context}}</pre>
<form method="post" action="/questions/{{.ID}}" style="display:block"><input type="hidden" name="token" value="{{$.QuestionToken}}">
{{$q := .}}{{range $i, $o := .Options}}<label style="display:block;margin:.3rem 0"><input type="radio" name="choice" value="{{inc $i}}" {{if eq (inc $i) $q.Recommend}}checked{{end}} required>
<b>{{$o.Label}}</b>{{if eq (inc $i) $q.Recommend}} (추천){{end}}{{if eq (inc $i) $q.Default}} (기본값){{end}}<div class="meta">{{$o.Detail}}</div></label>{{end}}
<p class="meta">추천 이유: {{.Why}}</p>
<input type="text" name="note" placeholder="덧붙일 말(선택)" style="width:100%;box-sizing:border-box"> <button style="margin-top:.4rem">답하기</button></form></details>
{{else}}<p class="meta">없다.</p>{{end}}
{{if .Answered}}<p class="meta">최근 답:</p><table>{{range .Answered}}<tr><td>#{{.ID}} {{.Title}}</td><td><b>{{.ChoiceLabel}}</b>{{if .Note}}<div class="meta">{{.Note}}</div>{{end}}</td><td class="meta">{{if eq .By "default"}}기본값{{else}}{{.By}}{{end}} · {{kst .Answered}}</td></tr>{{end}}</table>{{end}}

{{if .Instructions}}<h2>에이전트에게 지시</h2>
<form method="post" action="/instructions"><input type="hidden" name="token" value="{{.InstructionToken}}">
<textarea name="text" rows="4" maxlength="2000" placeholder="무엇을 해 달라는지, 어떻게 되면 끝인지" required>{{.Draft}}</textarea>
<button name="when" value="next">지시하기</button>{{if .Runs}} <button name="when" value="now">지시하고 지금 실행</button>{{end}}</form>
<p class="meta">다음 실행이 가장 먼저 읽고 처리한다. 지시로도 쓰기 스위치·정책·승인은 건너뛰지 못한다.</p>
{{range .InstrOpen}}<details open><summary><b>#{{.ID}}</b> <span class="state on">{{istate .State}}</span> <span class="meta">· {{kst .Given}}</span></summary>
<pre>{{.Text}}</pre>{{if .Note}}<p class="meta">{{.Agent}} · {{kst .Updated}}</p><pre>{{.Note}}</pre>{{end}}
<form method="post" action="/instructions/{{.ID}}/cancel"><input type="hidden" name="token" value="{{$.InstructionToken}}"><button class="danger">취소</button></form></details>
{{end}}{{range .InstrClosed}}<details><summary><b>#{{.ID}}</b> <span class="state {{if eq .State "done"}}on{{else}}off{{end}}">{{istate .State}}</span> {{short .Text 60}} <span class="meta">· {{kst .Updated}}</span></summary>
<pre>{{.Text}}</pre>{{if .Note}}<p class="meta">{{.Agent}}</p><pre>{{.Note}}</pre>{{end}}</details>
{{end}}
{{end}}<h2>승인 대기 {{.Pending}}건</h2>
<p><a href="/approvals">승인 페이지로</a></p>

<h2>에이전트 실행</h2>
{{if .Runs}}
<p class="meta">매일 {{.Hours}}시 KST · 하루 {{.Cap}}회(오늘 {{.Used}}회 사용) · 회당 {{.Deadline}} · {{.Model}}</p>
<form method="post" action="/runs"><input type="hidden" name="token" value="{{.RunsToken}}">
<input type="text" name="reason" placeholder="사유(필수)" required><button>지금 실행</button></form>
{{range .RunList}}<details><summary>#{{.Run}} · {{kst .Started}} · {{.Trigger}} · <b>{{if .Outcome}}{{.Outcome}}{{else}}실행 중{{end}}</b>{{if .CostUSD}} · {{usd .CostUSD}}{{end}}</summary>
<pre>{{if .Result}}{{.Result}}{{else}}(보고 없음){{end}}</pre></details>
{{else}}<p>아직 실행이 없다.</p>{{end}}
{{else}}<p class="meta">꺼져 있다(AGENT_RUNS).</p>{{end}}
{{if .ReviewsOn}}
<h2>리뷰 대기 PR</h2>
{{if .ReviewsErr}}<p>GitHub 을 읽지 못했다.</p>
{{else if .Reviews}}<table><tr><th>PR</th><th>제목</th><th>이슈</th><th>판정</th><th>pr-gate</th><th>연 지</th></tr>
{{range .Reviews}}<tr><td><a href="https://github.com/dlddu/venture-loop/pull/{{.Number}}" target="_blank" rel="noopener">#{{.Number}}</a></td><td>{{short .Title 80}}</td>
<td>{{if .Issue}}<a href="https://github.com/dlddu/venture-loop/issues/{{.Issue}}" target="_blank" rel="noopener">#{{.Issue}}</a>{{else}}—{{end}}</td><td>{{.Verdict}}</td><td>{{.CI}}</td><td>{{.Age}}</td></tr>{{end}}</table>
{{else}}<p>리뷰 대기 없음</p>{{end}}
{{end}}
{{if .Dev}}
<h2>개발 에이전트</h2>
<p class="meta">매일 {{.DevHours}}시 {{.DevZone}} · 오늘 {{.DevUsed}}/{{.DevCap}}회</p>
{{if .DevList}}<table><tr><th>#</th><th>이슈</th><th>시도</th><th>시작</th><th>결과</th><th>PR</th></tr>
{{range .DevList}}<tr><td>{{.Run}}</td><td><a href="https://github.com/dlddu/venture-loop/issues/{{.Issue}}" target="_blank" rel="noopener">#{{.Issue}}</a></td><td>{{.Attempt}}</td><td>{{kst .Started}}</td>
<td>{{if .Outcome}}{{.Outcome}}{{else}}실행 중{{end}}</td><td>{{if .PR}}<a href="https://github.com/dlddu/venture-loop/pull/{{.PR}}" target="_blank" rel="noopener">#{{.PR}}</a>{{else}}—{{end}}</td></tr>{{end}}</table>
{{else}}<p>아직 실행이 없다.</p>{{end}}
{{end}}

<h2>정산</h2>
{{range .Settles}}<p class="meta">{{.Label}}</p>
<table><tr><th>실험</th><th class="num">주문</th><th class="num">매출</th><th class="num">수수료</th><th class="num">환불</th><th class="num">순이익</th></tr>
{{range .Report.Lines}}<tr><td>{{.Experiment}}</td><td class="num">{{.Orders}}</td><td class="num">{{money .Revenue .Currency}}</td><td class="num">{{money .Fees .Currency}}{{if .FeesEstimated}}*{{end}}</td><td class="num">{{money .Refunds .Currency}}</td><td class="num"><b>{{money .NetProfit .Currency}}</b></td></tr>
{{else}}<tr><td colspan="6">없음</td></tr>{{end}}</table>{{end}}
<p class="meta">* 수수료를 Polar 가 알려 주지 않아 추정한 주문이 있다.</p>

<h2>최근 요청</h2>
<table><tr><th>#</th><th>시각</th><th>행동</th><th>판정</th><th>결과</th></tr>
{{range .Requests}}<tr><td>{{.ID}}</td><td>{{kst .Time}}</td><td>{{.Action}}{{if .Experiment}} · {{.Experiment}}{{end}}<div class="meta">{{.Agent}} · {{short .Reason 80}}</div></td>
<td>{{.Verdict}}<div class="meta">{{.Rule}}</div></td><td>{{.Outcome}}{{if .Result}}<div class="meta">{{short .Result 80}}</div>{{end}}</td></tr>{{end}}</table>

<h2>긴급 중단</h2>
<form method="post" action="/pause"><input type="hidden" name="token" value="{{.PauseToken}}">
<input type="text" name="experiment" placeholder="실험 이름" required pattern="[a-z0-9][a-z0-9-]{0,29}">
<input type="text" name="reason" placeholder="사유(필수)" required><button class="danger">일시정지</button></form>
<p class="meta">Flux 적용을 멈추고 Deployment 를 0 으로 줄인다. 다시 켜는 것은 사람이 클러스터에서 한다.</p>
</body></html>`))

type settleView struct {
	Label  string
	Report settle.Report
}

func (h *Handler) console(w http.ResponseWriter, r *http.Request) { h.renderConsole(w, r, "") }

func (h *Handler) renderConsole(w http.ResponseWriter, r *http.Request, msg string) {
	h.renderDraft(w, r, msg, "")
}

// renderDraft renders the console with draft kept in the instruction box, so a
// refused instruction is not lost.
func (h *Handler) renderDraft(w http.ResponseWriter, r *http.Request, msg, draft string) {
	u, ctx := user(r), r.Context()
	st := h.gw.Status()
	now := time.Now()
	todayFrom, todayTo := settle.Day(now)
	month := h.gw.Settle(now.AddDate(0, 0, -30), now)
	data := map[string]any{
		"User": u, "Now": now.In(kst).Format("2006-01-02 15:04"), "Version": h.version, "Msg": msg,
		"Writes": st.WritesEnabled, "Forced": st.ForcedDisabled, "Pending": len(h.gw.Pending()),
		"WritesToken": h.sign(u, "writes"), "RunsToken": h.sign(u, "runs"), "PauseToken": h.sign(u, "pause"),
		"Settles": []settleView{
			{"오늘", h.gw.Settle(todayFrom, todayTo)},
			{"최근 30일", month},
		},
		"Requests":      reverse(h.gw.RecentRequests(30)),
		"Runs":          h.runs != nil,
		"Experiments":   h.experimentRows(ctx, month),
		"ExperimentsOn": h.experiments != nil,
		"QuestionToken": h.sign(u, "question"),
	}
	if h.questions != nil {
		var open, done []questions.Question
		for _, q := range h.questions.All() {
			if q.Open() {
				open = append(open, q)
			} else {
				done = append(done, q)
			}
		}
		if len(done) > 5 {
			done = done[len(done)-5:]
		}
		data["Open"], data["Answered"] = open, reverse(done)
	} else {
		data["Open"] = []questions.Question{}
	}
	if h.instructions != nil {
		open, closed := h.instructions.Split(5)
		data["Instructions"], data["InstructionToken"], data["Draft"] = true, h.sign(u, "instruction"), draft
		data["InstrOpen"], data["InstrClosed"] = open, reverse(closed)
	}
	if h.runs != nil {
		all := h.runs.Runs()
		var shown []runs.Run
		for i := len(all) - 1; i >= 0 && len(shown) < 12; i-- {
			if all[i].Outcome != "skipped" {
				shown = append(shown, all[i])
			}
		}
		hours := make([]string, len(h.runs.Cfg.Hours))
		for i, x := range h.runs.Cfg.Hours {
			hours[i] = fmt.Sprint(x)
		}
		data["RunList"] = shown
		data["Hours"] = strings.Join(hours, "·")
		data["Cap"] = h.runs.Cfg.DailyCap
		data["Used"] = h.runs.UsedToday()
		data["Deadline"] = h.runs.Cfg.Deadline.String()
		data["Model"] = h.runs.Cfg.Model
	}
	if h.reviews != nil {
		rows, err := h.reviewRows(ctx, now)
		data["ReviewsOn"], data["Reviews"], data["ReviewsErr"] = true, rows, err != nil
	}
	if h.dev != nil {
		all := h.dev.Runs()
		if len(all) > 5 {
			all = all[len(all)-5:]
		}
		hours := make([]string, len(h.dev.Cfg.Hours))
		for i, x := range h.dev.Cfg.Hours {
			hours[i] = fmt.Sprint(x)
		}
		zone := "KST"
		if h.dev.Cfg.Loc != nil {
			zone = h.dev.Cfg.Loc.String()
		}
		data["Dev"], data["DevList"] = true, reverse(all)
		data["DevHours"], data["DevZone"] = strings.Join(hours, "·"), zone
		data["DevUsed"], data["DevCap"] = h.dev.UsedToday(), h.dev.Cfg.DailyCap
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := consolePage.Execute(w, data); err != nil {
		slog.Error("console page", "error", err)
	}
}

func reverse[T any](s []T) []T {
	out := make([]T, len(s))
	for i, v := range s {
		out[len(s)-1-i] = v
	}
	return out
}

func reasonOf(r *http.Request) string { return strings.TrimSpace(r.PostForm.Get("reason")) }

func (h *Handler) postWrites(w http.ResponseWriter, r *http.Request) {
	if !h.checkForm(w, r, "writes") {
		return
	}
	u, reason := user(r), reasonOf(r)
	if reason == "" {
		h.renderConsole(w, r, "사유를 적어야 한다.")
		return
	}
	enabled := r.PostForm.Get("enabled") == "true"
	if err := h.gw.SetWrites(enabled, "owner:"+u, reason); err != nil {
		h.renderConsole(w, r, "바꾸지 못했다: "+err.Error())
		return
	}
	slog.Warn("write switch changed on the console", "enabled", enabled, "by", u)
	h.renderConsole(w, r, map[bool]string{true: "쓰기 스위치를 켰다.", false: "쓰기 스위치를 껐다."}[enabled])
}

func (h *Handler) postRun(w http.ResponseWriter, r *http.Request) {
	if !h.checkForm(w, r, "runs") {
		return
	}
	u, reason := user(r), reasonOf(r)
	if h.runs == nil {
		h.renderConsole(w, r, "에이전트 실행이 꺼져 있다.")
		return
	}
	if reason == "" {
		h.renderConsole(w, r, "사유를 적어야 한다.")
		return
	}
	run, err := h.runs.StartNow(r.Context(), "owner:"+u+": "+reason)
	if err != nil {
		h.renderConsole(w, r, "시작하지 않았다: "+err.Error())
		return
	}
	h.renderConsole(w, r, fmt.Sprintf("실행 #%d 시작(%s). 끝나면 푸시가 온다.", run.Run, run.Job))
}

func (h *Handler) postPause(w http.ResponseWriter, r *http.Request) {
	if !h.checkForm(w, r, "pause") {
		return
	}
	u, reason := user(r), reasonOf(r)
	exp := strings.TrimSpace(r.PostForm.Get("experiment"))
	if reason == "" || exp == "" {
		h.renderConsole(w, r, "실험 이름과 사유를 적어야 한다.")
		return
	}
	d, err := h.gw.Handle(gateway.Request{Agent: "owner:" + u, Action: "experiment.pause", Experiment: exp, Reason: reason})
	if err != nil {
		h.renderConsole(w, r, "기록하지 못해 하지 않았다: "+err.Error())
		return
	}
	msg := fmt.Sprintf("#%d 일시정지 %s: %s / %s", d.ID, exp, d.Verdict, d.Outcome)
	if d.Detail != "" {
		msg += " (" + d.Detail + ")"
	}
	h.renderConsole(w, r, msg)
}

func (h *Handler) postAnswer(w http.ResponseWriter, r *http.Request) {
	if !h.checkForm(w, r, "question") {
		return
	}
	u := user(r)
	if h.questions == nil {
		h.renderConsole(w, r, "질문 기능이 꺼져 있다.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	choice, cerr := strconv.Atoi(r.PostForm.Get("choice"))
	if err != nil || cerr != nil {
		h.renderConsole(w, r, "선택지를 골라야 한다.")
		return
	}
	q, err := h.questions.Answer(id, choice, r.PostForm.Get("note"), "owner:"+u)
	if err != nil {
		h.renderConsole(w, r, fmt.Sprintf("#%d 에 답하지 못했다: %v", id, err))
		return
	}
	slog.Info("owner answered", "question", id, "choice", choice, "by", u)
	h.renderConsole(w, r, fmt.Sprintf("#%d 에 '%s' 로 답했다. 다음 에이전트 실행이 따른다.", id, q.ChoiceLabel()))
}

// postInstruction records an instruction and, when asked, starts a run for it.
// The instruction stays even when the run does not start (budget, a run in
// progress): the next scheduled run reads it.
func (h *Handler) postInstruction(w http.ResponseWriter, r *http.Request) {
	if !h.checkForm(w, r, "instruction") {
		return
	}
	u, text := user(r), r.PostForm.Get("text")
	if h.instructions == nil {
		h.renderConsole(w, r, "지시 기능이 꺼져 있다.")
		return
	}
	i, err := h.instructions.Give(text, "owner:"+u)
	if err != nil {
		h.renderDraft(w, r, "지시를 남기지 못했다: "+err.Error(), text)
		return
	}
	slog.Info("owner instruction", "id", i.ID, "by", u)
	msg := fmt.Sprintf("지시 #%d 를 남겼다. ", i.ID)
	if r.PostForm.Get("when") != "now" || h.runs == nil {
		h.renderConsole(w, r, msg+"다음 에이전트 실행이 읽는다.")
		return
	}
	run, err := h.runs.StartNow(r.Context(), fmt.Sprintf("owner:%s: 지시 #%d", u, i.ID))
	if err != nil {
		h.renderConsole(w, r, msg+"지금 시작하지는 못했다: "+err.Error()+". 다음 정기 실행이 읽는다.")
		return
	}
	h.renderConsole(w, r, msg+fmt.Sprintf("실행 #%d 이 시작됐다. 끝나면 푸시가 온다.", run.Run))
}

func (h *Handler) postCancelInstruction(w http.ResponseWriter, r *http.Request) {
	if !h.checkForm(w, r, "instruction") {
		return
	}
	u := user(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if h.instructions == nil || err != nil {
		h.renderConsole(w, r, "취소할 지시가 없다.")
		return
	}
	if _, err := h.instructions.Cancel(id, "owner:"+u); err != nil {
		h.renderConsole(w, r, fmt.Sprintf("지시 #%d 를 취소하지 못했다: %v", id, err))
		return
	}
	slog.Info("owner instruction cancelled", "id", id, "by", u)
	h.renderConsole(w, r, fmt.Sprintf("지시 #%d 를 취소했다.", id))
}
