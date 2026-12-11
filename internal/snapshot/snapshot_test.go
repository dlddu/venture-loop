package snapshot

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dlddu/venture-loop/internal/ledger"
)

func writeLedger(t *testing.T, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := ledger.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		l.Append("test", i)
	}
	l.Close()
	return path
}

func TestTakeCopiesAndVerifies(t *testing.T) {
	src := writeLedger(t, 3)
	dst := filepath.Join(t.TempDir(), "snap.jsonl")
	r, err := Take(src, dst)
	if err != nil || r.Entries != 3 || r.LastHash == "" || r.SHA256 == "" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
	a, _ := os.ReadFile(src)
	b, _ := os.ReadFile(dst)
	if !bytes.Equal(a, b) {
		t.Fatal("snapshot differs from a quiet ledger")
	}
}

func TestTakeDropsPartialLastLine(t *testing.T) {
	src := writeLedger(t, 2)
	f, _ := os.OpenFile(src, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"seq":3,"ty`) // an append in progress
	f.Close()
	r, err := Take(src, filepath.Join(t.TempDir(), "snap.jsonl"))
	if err != nil || r.Entries != 2 {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

func TestTakeRefusesTamperedLedger(t *testing.T) {
	src := writeLedger(t, 2)
	raw, _ := os.ReadFile(src)
	os.WriteFile(src, bytes.Replace(raw, []byte(`"data":0`), []byte(`"data":9`), 1), 0o640)
	dst := filepath.Join(t.TempDir(), "snap.jsonl")
	if _, err := Take(src, dst); !errors.Is(err, ledger.ErrBrokenChain) {
		t.Fatalf("want ErrBrokenChain, got %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("a refused snapshot must not leave a file behind")
	}
}

func TestTakeMissingLedger(t *testing.T) {
	r, err := Take(filepath.Join(t.TempDir(), "none"), filepath.Join(t.TempDir(), "snap"))
	if err != nil || r.Entries != 0 {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}
