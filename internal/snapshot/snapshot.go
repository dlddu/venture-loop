// Package snapshot copies the live ledger to a file that can be uploaded.
//
// The gateway may be appending while the snapshot is taken, so only complete
// lines (up to the last newline) are copied. The copy is then opened with
// ledger.Open, which verifies the whole hash chain: a snapshot is written only
// if the chain is intact, so a tampered ledger fails the daily job loudly
// instead of being archived as if it were fine.
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/dlddu/venture-loop/internal/ledger"
)

// Result describes one snapshot.
type Result struct {
	Entries  int    `json:"entries"`
	LastHash string `json:"last_hash"`
	Bytes    int    `json:"bytes"`
	SHA256   string `json:"sha256"`
}

// Take copies the complete lines of src to dst and verifies the copy.
// A missing src is an empty ledger: dst is not written and Entries is 0.
func Take(src, dst string) (Result, error) {
	raw, err := os.ReadFile(src)
	if os.IsNotExist(err) {
		return Result{}, nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("snapshot: read: %w", err)
	}
	if i := bytes.LastIndexByte(raw, '\n'); i >= 0 {
		raw = raw[:i+1]
	} else {
		raw = nil
	}
	if len(raw) == 0 {
		return Result{}, nil
	}
	if err := os.WriteFile(dst, raw, 0o640); err != nil {
		return Result{}, fmt.Errorf("snapshot: write: %w", err)
	}
	l, err := ledger.Open(dst)
	if err != nil {
		os.Remove(dst)
		return Result{}, fmt.Errorf("snapshot: refusing to archive: %w", err)
	}
	defer l.Close()
	entries := l.Entries()
	sum := sha256.Sum256(raw)
	return Result{
		Entries:  len(entries),
		LastHash: entries[len(entries)-1].Hash,
		Bytes:    len(raw),
		SHA256:   hex.EncodeToString(sum[:]),
	}, nil
}
