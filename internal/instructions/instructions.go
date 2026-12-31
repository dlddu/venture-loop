// Package instructions is how the owner tells the agents to do something
// without being asked first (internal/questions is the other direction).
//
// An instruction is a ledger line written on the console, which only the owner
// reaches. Agents read the open ones through the history tool before anything
// else and report on each: progress keeps it open for the next run, done and
// blocked close it. An instruction is not a permission: whatever it asks for
// still goes through the gateway and its policy.
package instructions

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dlddu/venture-loop/internal/gateway"
)

// Ledger types.
const (
	EntryGiven     = "instruction_given"
	EntryReported  = "instruction_reported"
	EntryCancelled = "instruction_cancelled"
)

// States.
const (
	StateOpen      = "open"      // nobody has reported yet
	StateProgress  = "progress"  // started, the next run continues
	StateDone      = "done"      // carried out
	StateBlocked   = "blocked"   // could not be carried out; the note says why
	StateCancelled = "cancelled" // withdrawn by the owner
)

// Limits.
const (
	MaxOpen = 5
	MaxText = 2000
	MaxNote = 1000
)

type given struct {
	Text string `json:"text"`
	By   string `json:"by"` // owner:<user>
}

type reported struct {
	Instruction int64  `json:"instruction"`
	State       string `json:"state"`
	Note        string `json:"note"`
	Agent       string `json:"agent"`
}

type cancelled struct {
	Instruction int64  `json:"instruction"`
	By          string `json:"by"`
}

// Instruction is one instruction with where it stands.
type Instruction struct {
	ID    int64     `json:"id"`
	Text  string    `json:"text"`
	By    string    `json:"by"`
	Given time.Time `json:"given"`
	State string    `json:"state"`
	// The last report (or the cancellation), once there is one.
	Note    string    `json:"note,omitempty"`
	Agent   string    `json:"agent,omitempty"`
	Updated time.Time `json:"updated,omitzero"`
}

// Open reports whether an agent still has to act on it.
func (i Instruction) Open() bool { return i.State == StateOpen || i.State == StateProgress }

// ErrNotOpen: the instruction is unknown, finished or cancelled.
var ErrNotOpen = errors.New("no open instruction with that id")

// Desk keeps the instructions.
type Desk struct {
	GW *gateway.Gateway

	mu sync.Mutex
}

// All reads every instruction from the ledger, oldest first.
func (d *Desk) All() []Instruction {
	byID := map[int64]*Instruction{}
	var order []int64
	for _, e := range d.GW.EntriesOf(EntryGiven) {
		var g given
		if json.Unmarshal(e.Data, &g) != nil {
			continue
		}
		byID[e.Seq] = &Instruction{ID: e.Seq, Text: g.Text, By: g.By, Given: e.Time, State: StateOpen}
		order = append(order, e.Seq)
	}
	// Reports and cancellations are only written while the instruction is open,
	// so a cancellation is always the last line about it.
	for _, e := range d.GW.EntriesOf(EntryReported) {
		var r reported
		if json.Unmarshal(e.Data, &r) != nil {
			continue
		}
		if i := byID[r.Instruction]; i != nil {
			i.State, i.Note, i.Agent, i.Updated = r.State, r.Note, r.Agent, e.Time
		}
	}
	for _, e := range d.GW.EntriesOf(EntryCancelled) {
		var c cancelled
		if json.Unmarshal(e.Data, &c) != nil {
			continue
		}
		if i := byID[c.Instruction]; i != nil {
			i.State, i.Updated = StateCancelled, e.Time
		}
	}
	out := make([]Instruction, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

// Split returns the open instructions and the last n closed ones, each oldest first.
func (d *Desk) Split(n int) (open, closed []Instruction) {
	open, closed = []Instruction{}, []Instruction{}
	for _, i := range d.All() {
		if i.Open() {
			open = append(open, i)
		} else {
			closed = append(closed, i)
		}
	}
	if len(closed) > n {
		closed = closed[len(closed)-n:]
	}
	return open, closed
}

// Give records an instruction from the owner.
func (d *Desk) Give(text, by string) (Instruction, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return Instruction{}, errors.New("지시 내용을 적어야 한다")
	}
	if n := len([]rune(text)); n > MaxText {
		return Instruction{}, fmt.Errorf("%d자까지 적을 수 있다(지금 %d자)", MaxText, n)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	open, _ := d.Split(0)
	if len(open) >= MaxOpen {
		return Instruction{}, fmt.Errorf("열린 지시가 이미 %d건이다. 끝나기를 기다리거나 취소한다", len(open))
	}
	for _, i := range open {
		if i.Text == text {
			return Instruction{}, fmt.Errorf("같은 지시 #%d 가 이미 열려 있다", i.ID)
		}
	}
	e, err := d.GW.Record(EntryGiven, given{Text: text, By: by})
	if err != nil {
		return Instruction{}, err
	}
	return Instruction{ID: e.Seq, Text: text, By: by, Given: e.Time, State: StateOpen}, nil
}

// Report records what an agent did about an open instruction.
func (d *Desk) Report(agent string, id int64, state, note string) (Instruction, error) {
	note = strings.TrimSpace(note)
	switch {
	case state != StateProgress && state != StateDone && state != StateBlocked:
		return Instruction{}, fmt.Errorf("state: %s, %s or %s", StateProgress, StateDone, StateBlocked)
	case note == "" || len([]rune(note)) > MaxNote:
		return Instruction{}, fmt.Errorf("note: what you did, how you checked it and what is left, 1..%d characters", MaxNote)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	i, err := d.open(id)
	if err != nil {
		return Instruction{}, err
	}
	e, err := d.GW.Record(EntryReported, reported{Instruction: id, State: state, Note: note, Agent: agent})
	if err != nil {
		return Instruction{}, err
	}
	i.State, i.Note, i.Agent, i.Updated = state, note, agent, e.Time
	return i, nil
}

// Cancel withdraws an open instruction.
func (d *Desk) Cancel(id int64, by string) (Instruction, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i, err := d.open(id)
	if err != nil {
		return Instruction{}, err
	}
	e, err := d.GW.Record(EntryCancelled, cancelled{Instruction: id, By: by})
	if err != nil {
		return Instruction{}, err
	}
	i.State, i.Updated = StateCancelled, e.Time
	return i, nil
}

func (d *Desk) open(id int64) (Instruction, error) {
	for _, i := range d.All() {
		if i.ID == id && i.Open() {
			return i, nil
		}
	}
	return Instruction{}, ErrNotOpen
}
