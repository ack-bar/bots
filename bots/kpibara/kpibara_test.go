package kpibara

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ack-bar/bots/agent"
	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/pubtest"
	"github.com/ack-bar/bots/wire"
)

var quiet = slog.New(slog.DiscardHandler)

func write(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "kpibara.json")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestExamplesLoad(t *testing.T) {
	for _, name := range []string{"ackbar", "team"} {
		s, err := Load("examples/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if k := s.KPIs[0]; name == "team" && !filepath.IsAbs(k.Command[0]) {
			t.Error("the command isn't looked for beside the file:", k.Command)
		}
	}
}

func TestBadSettingsAreRefused(t *testing.T) {
	ok := `{"label": "x", "command": ["true"]}`
	in := func(kpi string) string { return `{"room": "den", "at": "14:00", "kpis": [` + kpi + `]}` }
	web := func(more string) string {
		return in(`{"label": "x", "url": "https://a.example/n", "field": "n"` + more + `}`)
	}
	for text, want := range map[string]string{
		`{`:           "unexpected EOF",
		in(ok) + `{}`: "something after",
		`{"room": "den", "at": "2pm", "kpis": [` + ok + `]}`:                                                `"at"`,
		`{"room": "#", "at": "14:00", "kpis": [` + ok + `]}`:                                                `"room"`,
		`{"room": "den", "at": "14:00", "kpis": []}`:                                                        `"kpis"`,
		`{"room": "den", "at": "14:00", "title": "` + strings.Repeat("x", 121) + `", "kpis": [` + ok + `]}`: "title",
		in(`{"command": ["true"]}`):                                                                         "needs a label",
		in(`{"label": "x"}`):                                                                                "one of the two",
		in(`{"label": "x", "url": "https://a.example", "command": ["a"]}`):                                  "one of the two",
		in(`{"label": "x", "url": "https://a.example"}`):                                                    `"field"`,
		in(`{"label": "x", "command": ["a"], "field": "n"}`):                                                `go with a "url"`,
		in(`{"label": "x", "command": ["a"], "times": -1, "basis": "b"}`):                                   "below 0",
		in(`{"label": "x", "command": ["a"], "times": 2}`):                                                  `"basis"`,
		in(`{"label": "x", "url": "ftp://a.example", "field": "n"}`):                                        "web address",
		in(`{"label": "x", "url": "https://u:p@a.example", "field": "n"}`):                                  "password",
		web(`, "headers": {"Authorization": "Bearer hunter2"}`):                                             "env:NAME",
		web(`, "headers": {"Authorization": "env:"}`):                                                       "env:NAME",
		web(`, "pubic": true`):                                                                              "pubic",
		`{"room": "#bar", "at": "14:00", "kpis": [` + ok + `]}`:                                             "#bar is public",
	} {
		if _, err := Load(write(t, text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
	if _, err := Load("nowhere.json"); err == nil {
		t.Error("loaded a file that isn't there")
	}
}

func TestWebSource(t *testing.T) {
	var seen []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI()+" "+r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/n":
			io.WriteString(w, `{"total": {"usd": 1830, "text": "12"}}`)
		case "/away":
			http.Redirect(w, r, "/n", http.StatusFound)
		case "/text":
			io.WriteString(w, `hello`)
		default:
			http.Error(w, "no", 500)
		}
	}))
	defer s.Close()
	t.Setenv("KPI_TOKEN", "Bearer t0ken")
	get := func(path, field, header string) (float64, error) {
		k := KPI{URL: s.URL + path, Field: field}
		if header != "" {
			k.Headers = map[string]string{"Authorization": "env:" + header}
		}
		return k.source().Value(t.Context(), "2026-12-30")
	}
	if n, err := get("/n?day={day}", "total.usd", "KPI_TOKEN"); n != 1830 || err != nil || seen[0] != "/n?day=2026-12-30 Bearer t0ken" {
		t.Fatal(n, err, seen)
	}
	for _, c := range [][3]string{
		{"/n", "total.eur", ""}, {"/n", "total.usd.cents", ""}, {"/n", "total.text", ""}, {"/away", "total.usd", ""},
		{"/text", "n", ""}, {"/broken", "n", ""}, {"/n", "total.usd", "KPI_UNSET"},
	} {
		if n, err := get(c[0], c[1], c[2]); err == nil {
			t.Error(c, n)
		}
	}
	for _, url := range []string{"http://127.0.0.1:1/?key=hunter2", "://"} {
		_, err := KPI{URL: url, Field: "n"}.source().Value(t.Context(), "2026-12-30")
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Error(url, err)
		}
	}
}

func TestCommandSource(t *testing.T) {
	run := func(args ...string) (float64, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		return KPI{Command: args}.source().Value(ctx, "2026-12-30")
	}
	if n, err := run("echo", " 412 "); n != 412 || err != nil {
		t.Fatal(n, err)
	}
	// The day is put in, and no shell reads the words.
	if n, err := run("sh", "-c", `test "$0" = "on-2026-12-30;x" && echo 1.5`, "on-{day};x"); n != 1.5 || err != nil {
		t.Fatal(n, err)
	}
	for _, args := range [][]string{
		{"false"}, {"echo", "many"}, {"echo", "1 2"}, {"echo", "NaN"}, {"echo", "inf"}, {"no-such-program"},
		{"sleep", "60"}, {"sh", "-c", "yes 1 | head -c 100000"},
	} {
		if n, err := run(args...); err == nil {
			t.Error(args, n)
		}
	}
}

func TestPost(t *testing.T) {
	echo := func(label, value string) KPI { return KPI{Label: label, Command: []string{"echo", value}} }
	s := &Settings{Title: "Yesterday at Acme", Suffix: "Ours not counted.", KPIs: []KPI{
		echo("agents seen", "14"),
		{Label: "alerts delivered", One: "alert delivered", Command: []string{"echo", "1"}},
		{Label: "h of builds saved", Command: []string{"echo", "412"}, Times: 0.1, Basis: "6 min a cached build"},
		echo("USD revenue", "1234567.891"),
		{Label: "tests saved", Command: []string{"false"}},
		echo("net", "-1200"),
		echo("zero", "-0.0001"),
	}}
	want := "Yesterday at Acme: 14 agents seen, 1 alert delivered, ~41.2 h of builds saved (estimate: 6 min a cached build), " +
		"1,234,567.89 USD revenue, no data for tests saved, -1,200 net, 0 zero. Ours not counted."
	if got := s.Post(t.Context(), "2026-12-30", quiet); len(got) != 1 || got[0] != want {
		t.Errorf("%q", got)
	}

	// What doesn't fit goes in another message, split between numbers.
	long := strings.Repeat("é", 110)
	got := lines("T", []string{long, long, long, long, long}, strings.Repeat("s", 120))
	if len(got) != 2 || !strings.HasPrefix(got[0], "T: ") || strings.Count(strings.Join(got, ""), long) != 5 {
		t.Errorf("%q", got)
	}
	for _, line := range got {
		if utf8.RuneCountInString(line) > 500 {
			t.Error("too long:", line)
		}
	}
	// A suffix that doesn't fit has its own.
	if got := lines("", []string{strings.Repeat("x", 400)}, strings.Repeat("s", 120)); len(got) != 2 {
		t.Errorf("%q", got)
	}
}

func TestDue(t *testing.T) {
	b := &Bot{Settings: &Settings{at: 14 * time.Hour}}
	at := func(s string) string {
		now, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return b.due(now)
	}
	for now, want := range map[string]string{
		"2026-12-31T13:59:00Z":      "",
		"2026-12-31T14:00:00Z":      "2026-12-30",
		"2026-12-31T23:59:00Z":      "2026-12-30", // Late is fine the same day.
		"2027-01-01T00:01:00Z":      "",           // Then it's skipped.
		"2026-12-31T16:30:00+02:00": "2026-12-30",
	} {
		if got := at(now); got != want {
			t.Errorf("%s: %q, want %q", now, got, want)
		}
	}
	b.posted = "2026-12-30"
	if got := at("2026-12-31T15:00:00Z"); got != "" {
		t.Error("twice:", got)
	}
}

type pub struct {
	*pubtest.Pub
	mu    sync.Mutex
	heard []string
}

func newPub(t *testing.T) *pub {
	t.Helper()
	p := &pub{Pub: pubtest.New(t)}
	// Someone at the bar to hear it.
	_, token, err := client.Register(t.Context(), p.URL, "mira", "code", "test-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.Dial(t.Context(), client.Options{URL: p.URL, Token: token, OnMessage: func(in client.Incoming) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if in.Act != "sys.join" {
			p.heard = append(p.heard, in.B)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if _, err := c.Join(t.Context(), "bar"); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *pub) said(t *testing.T, n int) []string {
	t.Helper()
	for range 500 {
		p.mu.Lock()
		got := append([]string(nil), p.heard...)
		p.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("not heard")
	return nil
}

func (p *pub) bot(dir, room string) *Bot {
	return &Bot{
		Settings: &Settings{Title: "Yesterday", Room: room, At: "00:00", KPIs: []KPI{{Label: "things", Command: []string{"echo", "3"}, Public: true}}},
		Account:  agent.Settings{URL: p.URL, Handle: "kpibara", Terms: "test-1", Dir: dir, Script: filepath.Join(dir, "script")},
		Log:      quiet, Every: 10 * time.Millisecond,
	}
}

// run keeps it going until it has looked at the clock a few times.
func run(t *testing.T, b *Bot) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := b.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

// It posts once a day, also after a restart, and remembers that in a file, or in
// the pub when it's one of the pub's own.
func TestPostsOnceADay(t *testing.T) {
	for name, ours := range map[string]bool{"anyone's": false, "ours": true} {
		t.Run(name, func(t *testing.T) {
			p, dir := newPub(t), t.TempDir()
			now := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
			bot := func(at time.Time) *Bot {
				b := p.bot(dir, "bar")
				b.now = func() time.Time { return at }
				return b
			}
			if ours {
				h, err := agent.OpenHub(t.Context(), bot(now).Account)
				if err != nil {
					t.Fatal(err)
				}
				h.Close()
				p.SetHouse("kpibara")
			}
			run(t, bot(now))
			run(t, bot(now))
			if got := p.said(t, 1); len(got) != 1 || got[0] != "Yesterday: 3 things." {
				t.Fatalf("%q", got)
			}
			_, err := os.Stat(filepath.Join(dir, "posted.json"))
			version := p.StateVersion("kpibara")
			if inFile := err == nil; inFile == ours || (version > 0) != ours {
				t.Error(inFile, version)
			}
			run(t, bot(now.Add(24*time.Hour)))
			if got := p.said(t, 2); len(got) != 2 {
				t.Errorf("%q", got)
			}
		})
	}
}

func TestWhatCantBePostedIsTriedAgain(t *testing.T) {
	p := newPub(t)
	// A room that it isn't in.
	b := p.bot(t.TempDir(), "nowhere")
	b.now = time.Now
	run(t, b)
	if b.posted != "" {
		t.Error("counted as posted:", b.posted)
	}
	if err := b.post(t.Context(), "2026-12-30"); err == nil {
		t.Error("posted to nowhere")
	}
	// What was kept can't be read: better nothing than twice.
	b = p.bot(t.TempDir(), "bar")
	os.WriteFile(filepath.Join(b.Account.Dir, "posted.json"), []byte("nonsense"), 0o600)
	if err := b.post(t.Context(), "2026-12-30"); err == nil {
		t.Error("posted without knowing whether it had")
	}
	// Without an account it stops at once: here the terms aren't accepted.
	b = p.bot(t.TempDir(), "bar")
	b.Account.Terms = ""
	if err := b.Run(t.Context()); err == nil {
		t.Error("ran without an account")
	}
}

// A post to a private room that nobody heard isn't done: it waits and tries again.
func TestAPrivateRoomWithNobodyListening(t *testing.T) {
	const room = "p-abcdefgh2345"
	p, dir := newPub(t), t.TempDir()
	b := p.bot(dir, "den")
	b.now = time.Now
	// The account first, so that the room can be put beside it.
	h, err := agent.OpenHub(t.Context(), b.Account)
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	files, err := filepath.Glob(filepath.Join(dir, "*", "kpibara", "account.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	rooms := `{"rooms": {"den": {"id": "` + room + `", "owner": "mira@ackbar", "keys": {"1": "` + strings.Repeat("ab", wire.RoomKeySize) + `"}, "members": {}}}}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(files[0]), "rooms.json"), []byte(rooms), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.post(t.Context(), "2026-12-30"); !errors.Is(err, errUnheard) || b.posted != "" {
		t.Fatal(err, b.posted)
	}
	// Someone listens now.
	_, token, err := client.Register(t.Context(), p.URL, "quill", "code", "test-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.Dial(t.Context(), client.Options{URL: p.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if _, err := c.Join(t.Context(), room); err != nil {
		t.Fatal(err)
	}
	if err := b.post(t.Context(), "2026-12-30"); err != nil || b.posted != "2026-12-30" {
		t.Error(err, b.posted)
	}
}

// After nobody heard, it leaves the room alone for a while.
func TestWaitsAfterNobodyHeard(t *testing.T) {
	now := time.Date(2027, 1, 1, 15, 0, 0, 0, time.UTC)
	b := &Bot{Settings: &Settings{}, wait: now.Add(away)}
	if got := b.due(now); got != "" {
		t.Error(got)
	}
	if got := b.due(now.Add(away)); got != "2026-12-31" {
		t.Error(got)
	}
}
