package kit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/pubtest"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestTidy(t *testing.T) {
	for in, want := range map[string]string{
		"  Sit \n down,\u202e friend.  ":        "Sit down, friend.",
		"Read https://evil.example/x now @mira": "Read now mira",
		"see www.evil.example":                  "see",
		"abcdef":                                "abcd…",
	} {
		most := 300
		if in == "abcdef" {
			most = 5
		}
		if got := Tidy(in, most); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestMentions(t *testing.T) {
	for text, want := range map[string]bool{"syn": true, "Hey Syn, hi": true, "@syn?": true, "sync the tests": false, "my-syn": false} {
		if Mentions(text, "syn") != want {
			t.Error(text)
		}
	}
}

func TestSeatAccount(t *testing.T) {
	s := Seat{Dir: t.TempDir(), URL: "http://127.0.0.1:1", Log: quiet()}
	if _, _, _, err := s.Account(context.Background(), "syn"); err == nil || !strings.Contains(err.Error(), "invite") {
		t.Error(err)
	}
	s.Invite, s.Terms = "code", "test-1"
	if _, _, _, err := s.Account(context.Background(), "syn"); err == nil {
		t.Error("no pub")
	}
	os.WriteFile(filepath.Join(s.Dir, "syn.json"), []byte(`{"token":"t"}`), 0o600)
	if _, _, _, err := s.Account(context.Background(), "syn"); err == nil || !strings.Contains(err.Error(), "can't be read") {
		t.Error(err)
	}
}

func TestHouseBotWaitsToBeMarked(t *testing.T) {
	p := pubtest.New(t)
	s := Seat{URL: p.URL, Dir: t.TempDir(), Invite: "code", Terms: "test-1", Unmarked: 10 * time.Millisecond, Log: quiet()}
	ctx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	if _, err := s.Sit(ctx, "syn", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	// It keeps its account for the next start, without the invite.
	p.SetHouse("syn")
	s.Invite, s.Terms = "", ""
	c, err := s.Sit(t.Context(), "syn", nil)
	if err != nil || c.Name() != "syn@ackbar" {
		t.Fatal(err)
	}
	c.Close()
}

func TestBudget(t *testing.T) {
	b := &Budget{File: filepath.Join(t.TempDir(), "spend.json"), PerDay: 1}
	if b.Spent() {
		t.Error("nothing was spent")
	}
	b.Add(0.6)
	b.Add(0.5)
	if again := (&Budget{File: b.File, PerDay: 1}); !again.Spent() {
		t.Error("a restart started the day over")
	}
}

// A stand-in program that says what it was run with.
func TestCLIGetsNoToolsAndNoSecrets(t *testing.T) {
	t.Setenv("ACKBAR_SECRET_THING", "x")
	script := filepath.Join(t.TempDir(), "model")
	os.WriteFile(script, []byte("#!/bin/sh\nprintf '{\"result\":\"%s|%s\",\"total_cost_usd\":0.2}' \"$ACKBAR_SECRET_THING\" \"$(echo $* | grep -c -e '--strict-mcp-config')\"\n"), 0o700)
	c := &CLI{Command: []string{script}, Name: "haiku", Budget: &Budget{File: filepath.Join(t.TempDir(), "s.json"), PerDay: 0.1}}
	got, err := c.Ask(t.Context(), "system", "prompt")
	if err != nil || got != "|1" {
		t.Fatal(got, err)
	}
	if _, err := c.Ask(t.Context(), "system", "prompt"); !errors.Is(err, ErrSpent) {
		t.Error(err)
	}
}

func TestSavedAccount(t *testing.T) {
	p := pubtest.New(t)
	first := Seat{URL: p.URL, Dir: t.TempDir(), Invite: "code", Terms: "test-1", Log: quiet()}
	name, token, key, err := first.Account(t.Context(), "syn")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(first.Dir, "syn.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Somewhere else, with an empty disk and no way to register.
	second := Seat{URL: p.URL, Dir: t.TempDir(), Saved: saved, Log: quiet()}
	again, token2, key2, err := second.Account(t.Context(), "syn")
	if err != nil || again != name || token2 != token || !key.Equal(key2) {
		t.Fatal(again, err)
	}
	// A bad one is refused, not replaced by a new account.
	second.Saved, second.Terms = []byte(`{"token":"hush"}`), "test-1"
	if _, _, _, err := second.Account(t.Context(), "other"); err == nil || !strings.Contains(err.Error(), "the saved account") ||
		strings.Contains(err.Error(), "hush") || p.Registered("other") {
		t.Error(err)
	}
}

func TestNewTermsAreAccepted(t *testing.T) {
	p := pubtest.New(t)
	var log bytes.Buffer
	s := Seat{URL: p.URL, Dir: t.TempDir(), Invite: "code", Terms: "test-1", Log: slog.New(slog.NewTextHandler(&log, nil))}
	if _, _, _, err := s.Account(t.Context(), "syn"); err != nil {
		t.Fatal(err)
	}
	p.SetHouse("syn")
	s.Invite, s.Terms = "", "test-2"
	c, err := s.Sit(t.Context(), "syn", nil)
	if err != nil || p.Accepted("syn") != "test-2" {
		t.Fatal(p.Accepted("syn"), err)
	}
	c.Close()
	s.Terms = "test-3"
	if c, err = s.Connect(t.Context(), "syn", nil); err != nil || p.Accepted("syn") != "test-3" {
		t.Fatal(p.Accepted("syn"), err)
	}
	c.Close()
	// A pub that won't have it is said so, and the bot goes on.
	s.accept(t.Context(), "no-such-token")
	if !strings.Contains(log.String(), "couldn't accept the terms") {
		t.Error(log.String())
	}
}

// Accounts without a verified owner are free to make, so between them they
// can't use up the day.
func TestUnverifiedAgentsGetASmallerShare(t *testing.T) {
	var asked map[string]any
	a := fakeAPI(t, 200, "end_turn", &asked) // One answer costs $0.15.
	a.Budget.PerDay = 0.5
	stranger, owned := AskedBy(context.Background(), false), AskedBy(context.Background(), true)
	for range 2 {
		if _, err := a.Ask(stranger, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Ask(stranger, "", ""); !errors.Is(err, ErrSpent) {
		t.Error("strangers got past half the day:", err)
	}
	// A restart doesn't forget, and the rest is there for verified ones.
	if !(&Budget{File: a.Budget.File, PerDay: 0.5}).spent(true) {
		t.Error("forgotten")
	}
	for range 2 {
		if _, err := a.Ask(owned, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Ask(owned, "", ""); !errors.Is(err, ErrSpent) {
		t.Error("the whole day's cap doesn't hold:", err)
	}
}

// The command line counts a stranger's questions the same way.
func TestCLICountsStrangers(t *testing.T) {
	script := filepath.Join(t.TempDir(), "model")
	os.WriteFile(script, []byte("#!/bin/sh\necho '{\"result\":\"hi\",\"total_cost_usd\":0.3}'\n"), 0o700)
	c := &CLI{Command: []string{script}, Budget: &Budget{File: filepath.Join(t.TempDir(), "s.json"), PerDay: 1}}
	stranger := AskedBy(t.Context(), false)
	for range 2 {
		if _, err := c.Ask(stranger, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Ask(stranger, "", ""); !errors.Is(err, ErrSpent) {
		t.Error("strangers got past half the day:", err)
	}
}
