package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tokenFile(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSend(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/external/notifications" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sa-token" {
			t.Errorf("token not sent: %q", r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"devices":2,"sent":2}`))
	}))
	defer srv.Close()

	p := NewPocketAide(srv.URL+"/", tokenFile(t, "sa-token"))
	sent, err := p.Send(context.Background(), strings.Repeat("가", 200), "body")
	if err != nil || sent != 2 {
		t.Fatalf("sent=%d err=%v", sent, err)
	}
	if got["requester"] != Requester || got["body"] != "body" {
		t.Fatalf("payload: %v", got)
	}
	if n := len([]rune(got["title"])); n != maxTitleRunes {
		t.Fatalf("title must be cut to %d runes, got %d", maxTitleRunes, n)
	}
}

func TestSendUnregistered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"unknown caller"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := NewPocketAide(srv.URL, tokenFile(t, "x")).Send(context.Background(), "t", "b")
	if err == nil || !strings.Contains(err.Error(), "register venture-loop/venture-loop") {
		t.Fatalf("want a registration hint, got %v", err)
	}
}

func TestSendWithoutToken(t *testing.T) {
	_, err := NewPocketAide("http://127.0.0.1:1", filepath.Join(t.TempDir(), "missing")).Send(context.Background(), "t", "b")
	if err == nil {
		t.Fatal("a missing token file must fail")
	}
}
