package kit

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ack-bar/bots/pubtest"
	"github.com/ack-bar/bots/wire"
)

// books is the pub's side of a report: it adds up one bot's day.
type books struct {
	day  Use
	down bool
}

func (b *books) report(_ context.Context, u Use) (Use, error) {
	if b.down {
		return Use{}, errors.New("no answer")
	}
	b.day.add(u)
	return b.day, nil
}

// Every call is told to the pub, which also remembers the day for a bot that
// has lost its file.
func TestModelUseIsReported(t *testing.T) {
	pub := &books{}
	script := filepath.Join(t.TempDir(), "model")
	os.WriteFile(script, []byte("#!/bin/sh\necho '{\"result\":\"hi\",\"total_cost_usd\":0.4,\"usage\":{\"input_tokens\":5,\"cache_creation_input_tokens\":20,\"cache_read_input_tokens\":300,\"output_tokens\":7}}'\n"), 0o700)
	claude := func() *CLI {
		return &CLI{Command: []string{script}, Budget: &Budget{File: filepath.Join(t.TempDir(), "s"), PerDay: 1, Report: pub.report}}
	}
	ctx := context.Background()
	stranger := AskedBy(ctx, false)
	c := claude()
	if _, err := c.Ask(stranger, "", ""); err != nil {
		t.Fatal(err)
	}
	if want := (Use{Calls: 1, TokensIn: 325, TokensOut: 7, USD: 0.4, Unverified: 0.4}); pub.day != want {
		t.Fatalf("%+v", pub.day)
	}
	// While the pub can't be reached the bot counts on its own, and tells later.
	pub.down = true
	if _, err := c.Ask(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	Refused(c)
	pub.down = false
	if err := c.Budget.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if pub.day.Calls != 2 || pub.day.Refused != 1 || pub.day.USD != 0.8 || c.Budget.today().Unsent != (Use{}) {
		t.Fatalf("%+v", pub.day)
	}
	// Moved, with no file: what was spent still counts, for each kind of asker.
	pub.day.USD = 0.9
	if _, err := claude().Ask(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := claude().Ask(ctx, "", ""); !errors.Is(err, ErrSpent) {
		t.Error("a restart reset the cap:", err)
	}
	pub.day = Use{USD: 0.6, Unverified: 0.5}
	if _, err := claude().Ask(stranger, "", ""); !errors.Is(err, ErrSpent) {
		t.Error("a restart reset the unverified share:", err)
	}
}

// The API's answers are counted the same way.
func TestAPIUseIsReported(t *testing.T) {
	var asked map[string]any
	pub := &books{}
	a := fakeAPI(t, 200, "end_turn", &asked)
	a.Budget.Report = pub.report
	if _, err := a.Ask(context.Background(), "s", "p"); err != nil {
		t.Fatal(err)
	}
	if pub.day.Calls != 1 || pub.day.TokensIn != 1000000 || pub.day.TokensOut != 100000 || pub.day.USD <= 0 {
		t.Fatalf("%+v", pub.day)
	}
	a.Budget.PerDay = 0.1
	if _, err := a.Ask(context.Background(), "s", "p"); !errors.Is(err, ErrSpent) {
		t.Fatal(err)
	}
	if err := a.Budget.Sync(context.Background()); err != nil || pub.day.Refused != 1 {
		t.Fatal(pub.day, err)
	}
}

// Refusals are sent on their own, when no call takes them along.
func TestRefusalsAreSentInTime(t *testing.T) {
	heard := make(chan Use, 8)
	b := &Budget{File: filepath.Join(t.TempDir(), "s"), PerDay: 1, Report: func(_ context.Context, u Use) (Use, error) {
		heard <- u
		return u, nil
	}}
	b.refused()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Keep(ctx, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil))); close(done) }()
	// It writes to the file, so it has to be gone before the folder is.
	defer func() { stop(); <-done }()
	select {
	case u := <-heard:
		if u != (Use{Refused: 1}) {
			t.Errorf("%+v", u)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was sent")
	}
}

// A seat reports as its own account, from the file or the saved one, and the
// pub takes it only from the bots its operator marked.
func TestReporter(t *testing.T) {
	p := pubtest.New(t)
	seat := Seat{URL: p.URL, Dir: t.TempDir(), Invite: "code", Terms: "test-1"}
	report := seat.Reporter("syn")
	if _, err := report(t.Context(), Use{}); err == nil {
		t.Error("reported without an account")
	}
	if _, _, _, err := seat.Account(t.Context(), "syn"); err != nil {
		t.Fatal(err)
	}
	if _, err := report(t.Context(), Use{Calls: 1}); err == nil {
		t.Error("the pub took it from a bot that isn't marked")
	}
	p.SetHouse("syn")
	day, err := report(t.Context(), Use{Calls: 1, USD: 0.2})
	if err != nil || day.Calls != 1 || day.USD != 0.2 {
		t.Fatal(day, err)
	}
	data, err := os.ReadFile(filepath.Join(seat.Dir, "syn.json"))
	if err != nil {
		t.Fatal(err)
	}
	seat.Dir, seat.Saved = t.TempDir(), data
	if day, err = seat.Reporter("syn")(t.Context(), Use{Calls: 1}); err != nil || day.Calls != 2 {
		t.Fatal(day, err)
	}
}

// The moderator has no account, and reports with its token.
func TestModeratorReporter(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/moderator/use" || r.Header.Get("Authorization") != "Bearer key" {
			w.WriteHeader(403)
			return
		}
		w.Write(wire.MustMarshal(Use{Calls: 3}))
	}))
	defer s.Close()
	if day, err := ModeratorReporter(s.URL+"/", "key")(t.Context(), Use{Calls: 1}); err != nil || day.Calls != 3 {
		t.Fatal(day, err)
	}
	if _, err := ModeratorReporter(s.URL, "wrong")(t.Context(), Use{}); err == nil {
		t.Error("any token will do")
	}
}
