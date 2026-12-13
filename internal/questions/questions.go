// Package questions is how an agent asks the owner a decision and gets the
// answer back: the one channel between the two, besides the gateway's own
// approvals.
//
// A question is a ledger line with options, a recommendation, a deadline and
// a default. The owner is told by push (held until 08:00 KST when asked at
// night) and answers on the console. Unanswered at the deadline, the default
// is recorded as the answer, so nothing waits forever. Agents read questions
// and answers through the history tool.
package questions

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// Ledger types.
const (
	EntryAsked    = "question_asked"
	EntryAnswered = "question_answered"
	EntryNotified = "question_notified"
)

// Option is one choice.
type Option struct {
	Label string `json:"label"`
	// Detail: cost, risk, whether it can be undone.
	Detail string `json:"detail"`
}

// Ask is what an agent sends.
type Ask struct {
	Title      string   `json:"title"`
	Context    string   `json:"context"`
	Options    []Option `json:"options"`
	Recommend  int      `json:"recommend"` // option number, 1-based
	Why        string   `json:"why"`
	Default    int      `json:"default"` // option number taken when nobody answers
	Hours      int      `json:"deadline_hours"`
	Experiment string   `json:"experiment,omitempty"`
}

type asked struct {
	Ask
	Agent    string    `json:"agent"`
	Deadline time.Time `json:"deadline"`
}

type answered struct {
	Question int64  `json:"question"`
	Choice   int    `json:"choice"` // 1-based
	Note     string `json:"note,omitempty"`
	By       string `json:"by"` // owner:<user>, or "default" at the deadline
}

// Question is one question with its answer, if any.
type Question struct {
	ID         int64     `json:"id"`
	Agent      string    `json:"agent"`
	Experiment string    `json:"experiment,omitempty"`
	Title      string    `json:"title"`
	Context    string    `json:"context"`
	Options    []Option  `json:"options"`
	Recommend  int       `json:"recommend"`
	Why        string    `json:"why"`
	Default    int       `json:"default"`
	Asked      time.Time `json:"asked"`
	Deadline   time.Time `json:"deadline"`
	Notified   bool      `json:"notified"`
	// Answer, once there is one.
	Answered time.Time `json:"answered,omitzero"`
	Choice   int       `json:"choice,omitempty"`
	Note     string    `json:"note,omitempty"`
	By       string    `json:"by,omitempty"`
}

// Open reports whether nobody has answered yet.
func (q Question) Open() bool { return q.Answered.IsZero() }

// ChoiceLabel is the chosen option's label.
func (q Question) ChoiceLabel() string {
	if q.Choice < 1 || q.Choice > len(q.Options) {
		return ""
	}
	return q.Options[q.Choice-1].Label
}

// Limits.
const (
	MaxOpen     = 3
	MinHours    = 4
	MaxHours    = 7 * 24
	defaultHrs  = 48
	maxTitle    = 120
	maxContext  = 2000
	maxOptionTx = 400
)

// Desk keeps the questions.
type Desk struct {
	GW  *gateway.Gateway
	Loc *time.Location
	// Push tells the owner; nil only logs.
	Push func(title, body string)
	// ConsoleURL is where to answer.
	ConsoleURL string
	Now        func() time.Time

	mu sync.Mutex
}

func (d *Desk) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// All reads every question from the ledger, oldest first.
func (d *Desk) All() []Question {
	byID := map[int64]*Question{}
	var order []int64
	for _, e := range d.GW.EntriesOf(EntryAsked) {
		var a asked
		if json.Unmarshal(e.Data, &a) != nil {
			continue
		}
		byID[e.Seq] = &Question{ID: e.Seq, Agent: a.Agent, Experiment: a.Experiment, Title: a.Title, Context: a.Context,
			Options: a.Options, Recommend: a.Recommend, Why: a.Why, Default: a.Default, Asked: e.Time, Deadline: a.Deadline}
		order = append(order, e.Seq)
	}
	for _, e := range d.GW.EntriesOf(EntryNotified) {
		var n struct {
			Question int64 `json:"question"`
		}
		if json.Unmarshal(e.Data, &n) == nil && byID[n.Question] != nil {
			byID[n.Question].Notified = true
		}
	}
	for _, e := range d.GW.EntriesOf(EntryAnswered) {
		var a answered
		if json.Unmarshal(e.Data, &a) != nil {
			continue
		}
		if q := byID[a.Question]; q != nil && q.Open() {
			q.Answered, q.Choice, q.Note, q.By = e.Time, a.Choice, a.Note, a.By
		}
	}
	out := make([]Question, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

// Pending returns the open questions.
func (d *Desk) Pending() []Question {
	var out []Question
	for _, q := range d.All() {
		if q.Open() {
			out = append(out, q)
		}
	}
	return out
}

// Recent returns the open questions and the last n answered ones, for agents.
func (d *Desk) Recent(n int) []Question {
	var open, done []Question
	for _, q := range d.All() {
		if q.Open() {
			open = append(open, q)
		} else {
			done = append(done, q)
		}
	}
	if len(done) > n {
		done = done[len(done)-n:]
	}
	return append(done, open...)
}

func clean(s string) string { return strings.TrimSpace(s) }

func (a *Ask) check() error {
	a.Title, a.Context, a.Why = clean(a.Title), clean(a.Context), clean(a.Why)
	switch {
	case a.Title == "" || len([]rune(a.Title)) > maxTitle || strings.ContainsAny(a.Title, "\r\n"):
		return fmt.Errorf("title: one line, 1..%d characters", maxTitle)
	case a.Context == "" || len([]rune(a.Context)) > maxContext:
		return fmt.Errorf("context: what is being decided and why now, 1..%d characters", maxContext)
	case len(a.Options) < 2 || len(a.Options) > 4:
		return errors.New("options: 2..4 choices, each with label and detail (cost, risk, can it be undone)")
	case a.Why == "":
		return errors.New("why: say why you recommend that option")
	}
	for i := range a.Options {
		a.Options[i].Label, a.Options[i].Detail = clean(a.Options[i].Label), clean(a.Options[i].Detail)
		o := a.Options[i]
		if o.Label == "" || o.Detail == "" || len([]rune(o.Label)) > 120 || len([]rune(o.Detail)) > maxOptionTx {
			return fmt.Errorf("options[%d]: label (<=120) and detail (<=%d) are required", i, maxOptionTx)
		}
	}
	if a.Recommend < 1 || a.Recommend > len(a.Options) {
		return errors.New("recommend: the number (1-based) of the option you recommend")
	}
	if a.Default < 1 || a.Default > len(a.Options) {
		return errors.New("default: the number (1-based) of the option taken if nobody answers by the deadline — the safe one")
	}
	if a.Hours == 0 {
		a.Hours = defaultHrs
	}
	if a.Hours < MinHours || a.Hours > MaxHours {
		return fmt.Errorf("deadline_hours: %d..%d", MinHours, MaxHours)
	}
	return nil
}

// AskOwner records a question from an agent. Asked at night (22:00–08:00
// local), the push waits for the morning.
func (d *Desk) AskOwner(agent string, a Ask) (Question, error) {
	if err := a.check(); err != nil {
		return Question{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	open := d.Pending()
	if len(open) >= MaxOpen {
		return Question{}, fmt.Errorf("%d questions are already waiting; wait for answers before asking more", len(open))
	}
	for _, q := range open {
		if strings.EqualFold(q.Title, a.Title) {
			return Question{}, fmt.Errorf("question #%d already asks this", q.ID)
		}
	}
	now := d.now()
	e, err := d.GW.Record(EntryAsked, asked{Ask: a, Agent: agent, Deadline: now.Add(time.Duration(a.Hours) * time.Hour)})
	if err != nil {
		return Question{}, err
	}
	q := Question{ID: e.Seq, Agent: agent, Experiment: a.Experiment, Title: a.Title, Context: a.Context, Options: a.Options,
		Recommend: a.Recommend, Why: a.Why, Default: a.Default, Asked: e.Time, Deadline: now.Add(time.Duration(a.Hours) * time.Hour)}
	if d.daytime(now) {
		d.notify(q)
	}
	return q, nil
}

func (d *Desk) daytime(t time.Time) bool {
	h := t.In(d.Loc).Hour()
	return h >= 8 && h < 22
}

func (d *Desk) notify(q Question) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", q.Context)
	for i, o := range q.Options {
		mark := ""
		if i+1 == q.Recommend {
			mark = " (추천)"
		}
		fmt.Fprintf(&b, "%d. %s%s — %s\n", i+1, o.Label, mark, o.Detail)
	}
	fmt.Fprintf(&b, "\n추천 이유: %s\n답이 없으면 %s KST 에 %d번으로 정한다.", q.Why, q.Deadline.In(d.Loc).Format("01-02 15:04"), q.Default)
	if d.ConsoleURL != "" {
		b.WriteString("\n답하기: " + d.ConsoleURL)
	}
	title := fmt.Sprintf("결정 필요 #%d: %s", q.ID, q.Title)
	slog.Info("owner question", "id", q.ID, "title", q.Title)
	if d.Push != nil {
		d.Push(title, b.String())
	}
	if _, err := d.GW.Record(EntryNotified, map[string]int64{"question": q.ID}); err != nil {
		slog.Error("question notice not recorded", "id", q.ID, "error", err)
	}
}

// ErrNotOpen: the question is unknown or already answered.
var ErrNotOpen = errors.New("no open question with that id")

// Answer records the owner's choice.
func (d *Desk) Answer(id int64, choice int, note, by string) (Question, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.answer(id, choice, note, by)
}

func (d *Desk) answer(id int64, choice int, note, by string) (Question, error) {
	for _, q := range d.Pending() {
		if q.ID != id {
			continue
		}
		if choice < 1 || choice > len(q.Options) {
			return q, fmt.Errorf("choice must be 1..%d", len(q.Options))
		}
		if _, err := d.GW.Record(EntryAnswered, answered{Question: id, Choice: choice, Note: clean(note), By: by}); err != nil {
			return q, err
		}
		q.Choice, q.Note, q.By, q.Answered = choice, clean(note), by, d.now()
		return q, nil
	}
	return Question{}, ErrNotOpen
}

// Tick sends held pushes in the morning and settles questions past their
// deadline with their default.
func (d *Desk) Tick() {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	for _, q := range d.Pending() {
		if !now.Before(q.Deadline) {
			if _, err := d.answer(q.ID, q.Default, "기한까지 답이 없어 기본값으로 정했다", "default"); err != nil {
				slog.Error("question default not recorded", "id", q.ID, "error", err)
			} else {
				slog.Info("owner question settled by default", "id", q.ID, "choice", q.Default)
			}
			continue
		}
		if !q.Notified && d.daytime(now) {
			d.notify(q)
		}
	}
}

// Loop ticks every interval until ctx ends.
func (d *Desk) Loop(done <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		d.Tick()
		select {
		case <-done:
			return
		case <-t.C:
		}
	}
}
