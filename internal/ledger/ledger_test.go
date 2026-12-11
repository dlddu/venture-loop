package ledger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAppendAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := l.Append("test", map[string]int{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()

	l2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer l2.Close()
	got := l2.Entries()
	if len(got) != 3 || got[0].Prev != Genesis || got[2].Seq != 3 || got[1].Prev != got[0].Hash {
		t.Fatalf("unexpected entries: %+v", got)
	}
}

func TestEditedLineIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, _ := Open(path)
	l.Append("spend", map[string]int{"amount": 100})
	l.Append("spend", map[string]int{"amount": 200})
	l.Close()

	raw, _ := os.ReadFile(path)
	os.WriteFile(path, bytes.Replace(raw, []byte(`"amount":100`), []byte(`"amount":1`), 1), 0o640)

	if _, err := Open(path); !errors.Is(err, ErrBrokenChain) {
		t.Fatalf("want ErrBrokenChain, got %v", err)
	}
}

func TestRemovedLineIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, _ := Open(path)
	l.Append("a", 1)
	l.Append("b", 2)
	l.Append("c", 3)
	l.Close()

	raw, _ := os.ReadFile(path)
	lines := bytes.SplitAfter(raw, []byte("\n"))
	os.WriteFile(path, append(lines[0], lines[2]...), 0o640)

	if _, err := Open(path); !errors.Is(err, ErrBrokenChain) {
		t.Fatalf("want ErrBrokenChain, got %v", err)
	}
}

func TestTornWriteIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, _ := Open(path)
	l.Append("a", 1)
	l.Close()

	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"seq":2,"ty`)
	f.Close()

	if _, err := Open(path); !errors.Is(err, ErrBrokenChain) {
		t.Fatalf("want ErrBrokenChain, got %v", err)
	}
}
