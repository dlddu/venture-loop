package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecretFromFollowsTheFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "key")
	t.Setenv("X_SECRET_FILE", f)
	t.Setenv("X_SECRET", "from-env")
	get := secretFrom("X_SECRET")
	if got := get(); got != "from-env" {
		t.Fatalf("no file yet: got %q", got)
	}
	os.WriteFile(f, []byte("first\n"), 0o600)
	if got := get(); got != "first" {
		t.Fatalf("got %q", got)
	}
	os.WriteFile(f, []byte("rotated"), 0o600) // a Secret update, no restart
	if got := get(); got != "rotated" {
		t.Fatalf("got %q", got)
	}
}
