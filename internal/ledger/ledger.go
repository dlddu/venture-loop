// Package ledger is the gateway's append-only record.
//
// Every entry is one JSON line in a single file. Each entry carries the hash of
// the entry before it, so editing or removing any earlier line breaks the chain
// and Open refuses the file. There is no update or delete operation.
//
// Only one process may write the file: the Deployment runs one replica with the
// Recreate strategy. Daily copies to an S3 bucket with Object Lock are the copy
// nobody can rewrite; this file is the working copy.
package ledger

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Genesis is the prev hash of the first entry.
const Genesis = "0000000000000000000000000000000000000000000000000000000000000000"

// Entry is one line of the ledger.
type Entry struct {
	Seq  int64           `json:"seq"`
	Time time.Time       `json:"time"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
	Prev string          `json:"prev"`
	Hash string          `json:"hash"`
}

// Ledger appends entries to one file.
type Ledger struct {
	mu      sync.Mutex
	f       *os.File
	entries []Entry
	now     func() time.Time
}

// ErrBrokenChain means the file was changed after it was written.
var ErrBrokenChain = errors.New("ledger: hash chain is broken")

// Open opens or creates the ledger file and verifies every entry in it.
func Open(path string) (*Ledger, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	entries, err := readAll(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Ledger{f: f, entries: entries, now: time.Now}, nil
}

func readAll(r io.Reader) ([]Entry, error) {
	var entries []Entry
	prev := Genesis
	br := bufio.NewReader(r)
	for line := 1; ; line++ {
		raw, err := br.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(bytes.TrimSpace(raw)) > 0 {
				return nil, fmt.Errorf("%w: line %d has no newline (torn write)", ErrBrokenChain, line)
			}
			return entries, nil
		}
		if err != nil {
			return nil, fmt.Errorf("ledger: read: %w", err)
		}
		var e Entry
		if err := json.Unmarshal(raw, &e); err != nil {
			return nil, fmt.Errorf("%w: line %d: %v", ErrBrokenChain, line, err)
		}
		if e.Seq != int64(line) || e.Prev != prev || e.Hash != hashOf(e) {
			return nil, fmt.Errorf("%w: line %d", ErrBrokenChain, line)
		}
		entries = append(entries, e)
		prev = e.Hash
	}
}

func hashOf(e Entry) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\n%s\n%s\n%s\n", e.Seq, e.Time.UTC().Format(time.RFC3339Nano), e.Type, e.Prev)
	h.Write(e.Data)
	return hex.EncodeToString(h.Sum(nil))
}

// Append writes one entry and syncs it to disk before returning.
func (l *Ledger) Append(typ string, data any) (Entry, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return Entry{}, fmt.Errorf("ledger: encode %s: %w", typ, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	prev := Genesis
	if n := len(l.entries); n > 0 {
		prev = l.entries[n-1].Hash
	}
	e := Entry{
		Seq:  int64(len(l.entries) + 1),
		Time: l.now().UTC(),
		Type: typ,
		Data: raw,
		Prev: prev,
	}
	e.Hash = hashOf(e)
	line, err := json.Marshal(e)
	if err != nil {
		return Entry{}, fmt.Errorf("ledger: encode entry: %w", err)
	}
	if _, err := l.f.Write(append(line, '\n')); err != nil {
		return Entry{}, fmt.Errorf("ledger: write: %w", err)
	}
	if err := l.f.Sync(); err != nil {
		return Entry{}, fmt.Errorf("ledger: sync: %w", err)
	}
	l.entries = append(l.entries, e)
	return e, nil
}

// Entries returns a copy of every entry, oldest first.
func (l *Ledger) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry(nil), l.entries...)
}

// Close closes the file.
func (l *Ledger) Close() error { return l.f.Close() }
