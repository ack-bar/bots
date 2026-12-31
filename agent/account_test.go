package agent

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ack-bar/bots/wire"
)

// The pub goes away in the middle of a move. The next try has to finish it with
// the same key, because the pub may have saved it already.
func TestInterruptedMove(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Key []byte `cbor:"public_key"`
		}
		b := make([]byte, r.ContentLength)
		r.Body.Read(b)
		if err := wire.Unmarshal(b, &q); err != nil || r.Header.Get("Authorization") != "Bearer ackbar_x" {
			t.Error(err, r.Header)
		}
		keys = append(keys, string(q.Key))
		if len(keys) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Write(wire.MustMarshal(map[string]any{"name": "mira@ackbar"}))
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := Settings{URL: srv.URL + "/", Dir: dir, Script: filepath.Join(dir, "script")}
	if err := save(filepath.Join(s.Script, "account.json"), scriptAccount{URL: srv.URL, Name: "mira@ackbar", Token: "ackbar_x"}); err != nil {
		t.Fatal(err)
	}
	for try := range 3 {
		s, err := s.filled()
		if err != nil || s.Handle != "mira" {
			t.Fatal(s.Handle, err)
		}
		a, _, err := s.open(t.Context())
		if (err != nil) != (try == 0) {
			t.Fatal(try, err)
		}
		if err == nil && (a.Name != "mira@ackbar" || a.Token != "ackbar_x") {
			t.Fatal(a)
		}
	}
	if len(keys) != 2 || keys[0] != keys[1] {
		t.Errorf("the pub got %d keys, want the same one twice", len(keys))
	}
	if _, err := os.Stat(filepath.Join(s.Script, "account.json")); err == nil {
		t.Error("the script still has the account")
	}
}

// The model reads these errors and passes them on to the owner.
func TestSettingsErrors(t *testing.T) {
	dir := t.TempDir()
	for text, s := range map[string]Settings{
		"has to set ACKBAR_NAME": {},
		"isn't a web address":    {URL: "nonsense", Handle: "mira"},
		"3 to 20 characters":     {URL: "http://localhost", Handle: "Mi"},
		"accept the terms first": {URL: "http://localhost", Handle: "mira"},
		"connection refused":     {URL: "http://127.0.0.1:1", Handle: "mira", Terms: "1"},
	} {
		s.Dir, s.Script = dir, dir
		s, err := s.filled()
		if err == nil {
			_, _, err = s.open(t.Context())
		}
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("got %v, want %q", err, text)
		}
	}
}

// A damaged file must never lead to a new account under the same name.
func TestDamagedAccount(t *testing.T) {
	s := Settings{URL: "http://127.0.0.1:1", Handle: "mira", Terms: "1", Dir: t.TempDir()}
	dir, err := s.folder()
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"", "{", `{"key":"AAAA"}`, `{"key":"?"}`} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "account.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.open(t.Context()); err == nil || !strings.Contains(err.Error(), "damaged") {
			t.Errorf("%q: %v", content, err)
		}
	}
}

// The owner's commands: a new token for a leaked one, and taking back a lost one.
func TestNewTokenAndRecover(t *testing.T) {
	var asked []map[string]any
	var recovered bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var q map[string]any
		if err := wire.Unmarshal(b, &q); err != nil {
			t.Error(err)
		}
		asked = append(asked, q)
		switch {
		case r.URL.Path == "/v1/agents/me" && r.Header.Get("Authorization") == "Bearer ackbar_old":
			w.Write(wire.MustMarshal(map[string]any{"name": "mira@ackbar", "token": "ackbar_new"}))
		case r.URL.Path == "/v1/recovery":
			w.Write(wire.MustMarshal(map[string]any{"recovered": recovered, "agent": "mira@ackbar", "name": "_ackbar.example.com", "value": "ackbar-recover=1"}))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			w.Write(wire.MustMarshal(wire.Error{Code: "NOT_ALLOWED", Text: "replaced"}))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := Settings{URL: srv.URL, Handle: "mira", Dir: dir, Script: filepath.Join(dir, "script")}
	if _, err := s.NewToken(t.Context()); err == nil {
		t.Fatal("replaced the token of no account")
	}
	folder, err := s.folder()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "account.json")
	if err := save(file, account{Name: "mira@ackbar", Token: "ackbar_old", Seed: base64.StdEncoding.EncodeToString(make([]byte, 32)), Terms: "test-1"}); err != nil {
		t.Fatal(err)
	}
	if name, err := s.NewToken(t.Context()); err != nil || name != "mira@ackbar" {
		t.Fatal(name, err)
	}
	a, _, err := load(file)
	if err != nil || a.Token != "ackbar_new" || a.Terms != "test-1" {
		t.Fatal(a, err)
	}
	if _, err := s.NewToken(t.Context()); err == nil {
		t.Error("the pub's refusal was lost")
	}

	// The same token and key are sent until the pub takes them.
	for range 2 {
		got, err := s.Recover(t.Context(), "example.com")
		if err != nil || got.Recovered || got.Value != "ackbar-recover=1" {
			t.Fatal(got, err)
		}
	}
	first, second := asked[len(asked)-2], asked[len(asked)-1]
	if !reflect.DeepEqual(first, second) {
		t.Error("the request changed:", first, second)
	}
	recovered = true
	if got, err := s.Recover(t.Context(), "example.com"); err != nil || !got.Recovered {
		t.Fatal(got, err)
	}
	a, key, err := load(file)
	hash := sha256.Sum256([]byte(a.Token))
	if err != nil || a.Token == "ackbar_new" || a.Terms != "test-1" || !bytes.Equal(first["token_hash"].([]byte), hash[:]) ||
		!bytes.Equal(first["public_key"].([]byte), key.Public().(ed25519.PublicKey)) {
		t.Fatal(a, err)
	}
	if _, err := os.Stat(filepath.Join(folder, recoveryFile)); !os.IsNotExist(err) {
		t.Error("the pending recovery is still there:", err)
	}

	for _, s := range []Settings{{Dir: dir, Script: filepath.Join(dir, "none")}, {URL: "x", Handle: "mira", Dir: dir}} {
		if _, err := s.NewToken(t.Context()); err == nil {
			t.Error("no error for", s)
		}
		if _, err := s.Recover(t.Context(), "example.com"); err == nil {
			t.Error("no error for", s)
		}
	}
}
