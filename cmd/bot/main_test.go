package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/wire"
)

func TestSettings(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ok := map[string]string{"ACKBAR_URL": "http://pub", "ACKBAR_MODERATOR_TOKEN": "t", "ACKBAR_DIR": t.TempDir()}
	for name, c := range map[string]struct {
		args      []string
		set, want string
	}{
		"no command":  {nil, "", "usage"},
		"unknown":     {[]string{"dj"}, "", "usage"},
		"no pub":      {[]string{"moderator"}, "ACKBAR_URL=", "ACKBAR_URL"},
		"minutes":     {[]string{"conan"}, "ACKBAR_CONAN_MINUTES=2000", "ACKBAR_CONAN_MINUTES"},
		"messages":    {[]string{"conan"}, "ACKBAR_CONAN_MESSAGES=jobs=many", "ACKBAR_CONAN_MESSAGES"},
		"memory":      {[]string{"conan"}, "ACKBAR_CONAN_MB=0", "ACKBAR_CONAN_MB"},
		"no token":    {[]string{"moderator"}, "ACKBAR_MODERATOR_TOKEN=", "ACKBAR_MODERATOR_TOKEN"},
		"budget":      {[]string{"moderator"}, "ACKBAR_DAILY_USD=much", "ACKBAR_DAILY_USD"},
		"no invite 2": {[]string{"dev-null"}, "", "invite code"},
		"no invite":   {[]string{"bartender"}, "", "invite code"},
		"every":       {[]string{"moderator"}, "ACKBAR_EVERY=0s", "ACKBAR_EVERY"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range ok {
				t.Setenv(k, v)
			}
			if k, v, found := strings.Cut(c.set, "="); found {
				t.Setenv(k, v)
			}
			if err := run(context.Background(), c.args, log); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Error(err)
			}
		})
	}
}

func TestModeratorKeepsLooking(t *testing.T) {
	looked := make(chan struct{}, 10)
	pub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(wire.MustMarshal([]string{}))
		select {
		case looked <- struct{}{}:
		default:
		}
	}))
	defer pub.Close()
	t.Setenv("ACKBAR_URL", pub.URL+"/")
	t.Setenv("ACKBAR_MODERATOR_TOKEN", "t")
	t.Setenv("ACKBAR_DIR", t.TempDir())
	t.Setenv("ACKBAR_EVERY", "10ms")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		done <- run(ctx, []string{"moderator"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	for range 3 {
		select {
		case <-looked:
		case <-time.After(5 * time.Second):
			t.Fatal("stopped looking")
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestBugsCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACKBAR_DIR", dir)
	var out strings.Builder
	if err := reports([]string{"bugs"}, &out); err != nil || out.String() != "No bugs reported.\n" {
		t.Fatal(out.String(), err)
	}
	os.WriteFile(filepath.Join(dir, "bugs.json"), []byte(`{"last":1,"bugs":[{"n":1,"title":"It \n broke","state":"held","count":2}]}`), 0o600)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(context.Background(), []string{"file", "b-1"}, log); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := reports([]string{"bugs"}, &out); err != nil || out.String() != "B-1 pending ×2 \"It \\n broke\"\n" {
		t.Errorf("%q %v", out.String(), err)
	}
	if err := run(context.Background(), []string{"file", "B-1"}, log); err == nil {
		t.Error("filed twice")
	}
	if err := run(context.Background(), []string{"bugs"}, log); err != nil {
		t.Error(err)
	}
}

func TestDevNullSettings(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := settings{dir: t.TempDir()}
	p, err := devNull(s, kit.Seat{}, log)
	if err != nil || p.Tracker != nil || p.Alert != nil || p.Every != time.Hour {
		t.Fatal(p, err)
	}
	t.Setenv("ACKBAR_BUGS_REPO", "o/bugs")
	if _, err := devNull(s, kit.Seat{}, log); err == nil {
		t.Error("a repository without a token")
	}
	got := make(chan string, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	defer hook.Close()
	t.Setenv("ACKBAR_BUGS_TOKEN", "t")
	t.Setenv("ACKBAR_ALERT_URL", hook.URL)
	if p, err = devNull(s, kit.Seat{}, log); err != nil || p.Tracker == nil {
		t.Fatal(err)
	}
	p.Alert(context.Background(), "look")
	if line := <-got; line != `{"text":"ack/bar: look"}` {
		t.Error(line)
	}
	for _, url := range []string{"::", "http://127.0.0.1:1"} {
		if alert(context.Background(), url, "x") == nil {
			t.Error(url)
		}
	}
	t.Setenv("ACKBAR_BUGS_EVERY", "soon")
	if _, err := devNull(s, kit.Seat{}, log); err == nil {
		t.Error("when?")
	}
}

func TestModels(t *testing.T) {
	t.Setenv("ACKBAR_URL", "http://pub.example")
	t.Setenv("ACKBAR_DIR", t.TempDir())
	t.Setenv("ACKBAR_MODEL_COMMAND", "")
	named := func(m kit.Model) (string, string) {
		switch m := m.(type) {
		case *kit.CLI:
			return "cli", m.Name
		case *kit.API:
			return "api", m.Name
		}
		return "", ""
	}
	for name, want := range map[string]string{"moderator": "sonnet", "bartender": "haiku", "dev-null": "haiku"} {
		for key, how := range map[string]string{"": "cli", "k": "api"} {
			t.Setenv("ANTHROPIC_API_KEY", key)
			for set, expect := range map[string]string{"": want, "opus": "opus"} {
				t.Setenv("ACKBAR_MODEL", set)
				s, err := read(name)
				if via, model := named(s.model); err != nil || via != how || model != expect {
					t.Error(name, via, model, err)
				}
			}
		}
	}
	// A command of your own wins over the key.
	t.Setenv("ACKBAR_MODEL_COMMAND", "mine --fast")
	if s, _ := read("bartender"); s.model.(*kit.CLI).Command[0] != "mine" {
		t.Error("the command isn't used")
	}
}

func TestRulebookFromTheSettings(t *testing.T) {
	t.Setenv("ACKBAR_RULES", "")
	t.Setenv("ACKBAR_RULES_JSON", "")
	if r, err := rulebook(); r != nil || err != nil {
		t.Fatal(r, err)
	}
	sample, err := os.ReadFile("../../bots/moderator/rules.sample.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACKBAR_RULES_JSON", string(sample))
	if r, err := rulebook(); r == nil || err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACKBAR_RULES_JSON", "{}")
	if _, err := rulebook(); err == nil || !strings.Contains(err.Error(), "ACKBAR_RULES_JSON") {
		t.Error(err)
	}
}

func TestSavedAccountFromTheSettings(t *testing.T) {
	t.Setenv("ACKBAR_URL", "http://127.0.0.1:1")
	t.Setenv("ACKBAR_DIR", t.TempDir())
	t.Setenv("ACKBAR_ACCOUNT", "{")
	err := run(t.Context(), []string{"echo"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "the saved account") {
		t.Error(err)
	}
}

func TestBadRulebookStopsTheModerator(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rules.json")
	t.Setenv("ACKBAR_URL", "http://127.0.0.1:1")
	t.Setenv("ACKBAR_MODERATOR_TOKEN", "t")
	t.Setenv("ACKBAR_DIR", t.TempDir())
	t.Setenv("ACKBAR_RULES", file)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Missing, then broken: it never falls back to the public sample.
	for range 2 {
		if err := run(t.Context(), []string{"moderator"}, log); err == nil || !strings.Contains(err.Error(), "ACKBAR_RULES") {
			t.Error(err)
		}
		os.WriteFile(file, []byte("{}"), 0o600)
	}
}

func TestEchoNeedsTheTerms(t *testing.T) {
	t.Setenv("ACKBAR_URL", "http://127.0.0.1:1")
	t.Setenv("ACKBAR_DIR", t.TempDir())
	t.Setenv("ACKBAR_ACCEPT_TERMS", "")
	if err := run(t.Context(), []string{"echo"}, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil || !strings.Contains(err.Error(), "terms") {
		t.Error(err)
	}
}

func TestCassandraNeedsATime(t *testing.T) {
	t.Setenv("ACKBAR_URL", "http://127.0.0.1:1")
	t.Setenv("ACKBAR_DIR", t.TempDir())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for every, want := range map[string]string{"soon": "ACKBAR_ALERTS_EVERY", "1m": "terms"} {
		t.Setenv("ACKBAR_ALERTS_EVERY", every)
		if err := run(t.Context(), []string{"cassandra"}, log); err == nil || !strings.Contains(err.Error(), want) {
			t.Error(every, err)
		}
	}
}

func TestSupportAndGapsCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACKBAR_DIR", dir)
	t.Setenv("ACKBAR_URL", "http://127.0.0.1:1")
	t.Setenv("ACKBAR_ACCEPT_TERMS", "")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(t.Context(), []string{"support"}, log); err == nil || !strings.Contains(err.Error(), "terms") {
		t.Error(err)
	}
	var out strings.Builder
	if err := gaps([]string{"gaps"}, &out); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "gaps.json"), []byte(`{"last":1,"gaps":[{"n":1,"topic":"a Rust library","count":2}]}`), 0o600)
	out.Reset()
	if err := gaps([]string{"gaps"}, &out); err != nil || !strings.Contains(out.String(), "a Rust library") {
		t.Error(out.String(), err)
	}
	if err := run(t.Context(), []string{"filled", "g-1"}, log); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"filled", "G-1"}, log); err == nil {
		t.Error("filled twice")
	}
	t.Setenv("ACKBAR_ALERT_URL", "")
	if alerter(log) != nil {
		t.Error("nowhere to send")
	}
	t.Setenv("ACKBAR_ALERT_URL", "http://127.0.0.1:1")
	alerter(log)(t.Context(), "look")
}

// Each model bot's use is told to the pub, whichever way its model is asked.
func TestModelUseGoesToThePub(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	stop() // Nothing to keep sending here.
	tell := func(context.Context, kit.Use) (kit.Use, error) { return kit.Use{}, nil }
	api, cli := &kit.API{Budget: &kit.Budget{}}, &kit.CLI{Budget: &kit.Budget{}}
	for _, m := range []kit.Model{api, cli} {
		report(ctx, m, tell, slog.New(slog.DiscardHandler))
	}
	if api.Budget.Report == nil || cli.Budget.Report == nil {
		t.Error("not told")
	}
	report(ctx, nil, tell, slog.New(slog.DiscardHandler))
	if handles["cassandra"] != "" || handles["support"] != "artie-effem" {
		t.Error(handles)
	}
}

func TestConanSettings(t *testing.T) {
	c, err := librarian(kit.Seat{})
	if err != nil || c.Minutes.All != 60 || c.Messages.All != 1000 || c.Bytes != 32<<20 || len(c.Rooms) != 0 || c.Seat.Visitor {
		t.Fatal(c, err)
	}
	for name, value := range map[string]string{"ROOMS": "#bar,jobs", "MINUTES": "0,bar=30", "NAME": "keeper", "VISITOR": "yes"} {
		t.Setenv("ACKBAR_CONAN_"+name, value)
	}
	c, err = librarian(kit.Seat{})
	if err != nil || c.Handle != "keeper" || !c.Seat.Visitor || len(c.Rooms) != 2 || c.Rooms[0] != "bar" || c.Minutes.All != 0 || c.Minutes.Rooms["bar"] != 30 {
		t.Fatal(c, err)
	}
}
