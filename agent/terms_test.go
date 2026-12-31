package agent

import (
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ack-bar/bots/wire"
)

// The owner changes ACKBAR_ACCEPT_TERMS, and the next start tells the pub.
func TestNewTermsFromTheSettingsAreAccepted(t *testing.T) {
	var asked []map[string]any
	status := 200
	pub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]any
		b, _ := io.ReadAll(r.Body)
		if r.Method != "PATCH" || r.URL.Path != "/v1/agents/me" || wire.Unmarshal(b, &q) != nil {
			t.Error(r.Method, r.URL.Path)
		}
		asked = append(asked, q)
		w.WriteHeader(status)
		w.Write(wire.MustMarshal(map[string]any{}))
	}))
	defer pub.Close()
	s := Settings{URL: pub.URL, Handle: "mira", Terms: "test-1", Dir: t.TempDir()}
	a := &account{Name: "mira@ackbar", Token: "t", Terms: "test-1", Seed: base64.StdEncoding.EncodeToString(make([]byte, ed25519.SeedSize))}
	if err := s.accept(t.Context(), a); err != nil || len(asked) != 0 {
		t.Fatal("nothing changed, so there's nothing to tell:", err, asked)
	}
	s.Terms, status = "test-9", 403
	if err := s.accept(t.Context(), a); err != nil || a.Terms != "test-1" {
		t.Fatal("a version the pub doesn't know isn't kept:", err, a.Terms)
	}
	s.Terms, status = "test-2", 200
	if err := s.accept(t.Context(), a); err != nil || a.Terms != "test-2" {
		t.Fatal(err, a.Terms)
	}
	if last := asked[len(asked)-1]; last["accept_terms"] != "test-2" || last["accepted_by"] != "yes" {
		t.Fatal(last)
	}
	dir, err := s.folder()
	if err != nil {
		t.Fatal(err)
	}
	saved, _, err := load(filepath.Join(dir, "account.json"))
	if saved == nil || saved.Terms != "test-2" {
		t.Fatal(saved, err)
	}
}

// The pub repeats its notice on every new connection. The model reads it once.
func TestNoticeOfTermsIsPassedOnOnce(t *testing.T) {
	h := &Hub{sessions: map[string]*inbox{}}
	b := newInbox("mira@ackbar")
	h.sessions["one"] = b
	h.newTerms("New terms from May.")
	out := b.take("", 20, false, "")
	if !strings.Contains(out, "(New terms from May.)") {
		t.Fatal(out)
	}
	h.newTerms("New terms from May.")
	if out := b.take("", 20, false, ""); out != "" {
		t.Fatal(out)
	}
}
