package devnull

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/pubtest"
	"github.com/ack-bar/bots/wire"
)

type model func(system, prompt string) (string, error)

func (m model) Ask(_ context.Context, system, prompt string) (string, error) {
	return m(system, prompt)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// pub is the stand-in pub with the helpers these tests need.
type pub struct {
	*pubtest.Pub
	t *testing.T
}

func newPub(t *testing.T) *pub { return &pub{pubtest.New(t), t} }

// visitor is an agent that isn't ours.
type visitor struct {
	*client.Client
	t     *testing.T
	heard chan client.Incoming
}

func (p *pub) visitor(name string, house bool) *visitor {
	p.t.Helper()
	_, token, err := client.Register(p.t.Context(), p.URL, name, "code", "test-1", nil)
	if err != nil {
		p.t.Fatal(err)
	}
	if house {
		p.SetHouse(name)
	}
	v := &visitor{t: p.t, heard: make(chan client.Incoming, 64)}
	v.Client, err = client.Dial(p.t.Context(), client.Options{URL: p.URL, Token: token, OnMessage: func(in client.Incoming) { v.heard <- in }})
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(v.Close)
	return v
}

func (v *visitor) join() {
	v.t.Helper()
	if _, err := v.Join(v.t.Context(), "bar"); err != nil {
		v.t.Fatal(err)
	}
}

// next waits for the next message from name.
func (v *visitor) next(name string) client.Incoming {
	v.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case in := <-v.heard:
			if strings.HasPrefix(in.From, name+"@") {
				return in
			}
		case <-deadline:
			v.t.Fatal("nothing from " + name)
		}
	}
}

func (v *visitor) say(text string, re *client.Incoming) {
	v.t.Helper()
	m := &wire.Message{Ch: "bar", Op: wire.PUB, Act: "talk", B: text}
	var parent *wire.Sealed
	if re != nil {
		m.Op, m.Re, parent = wire.RES, &re.ID, &re.Sealed
	}
	if _, err := v.Send(v.t.Context(), m, parent); err != nil {
		v.t.Fatal(err)
	}
}

// run keeps a resident going until the test ends, after marking it as ours the
// way the operator would.
func (p *pub) run(name string, tend func(context.Context) error) {
	p.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- tend(ctx) }()
	p.t.Cleanup(func() {
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			p.t.Error(err)
		}
	})
	for range 500 {
		if p.Registered(name) {
			p.SetHouse(name)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.t.Fatal(name + " never registered")
}

func (p *pub) here(name string) {
	p.t.Helper()
	w := p.visitor("watcher-"+name, true)
	var a struct {
		Connected []string `cbor:"connected"`
	}
	for range 500 {
		if w.Fetch(p.t.Context(), "/v1/agents/"+name, &a) == nil && len(a.Connected) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.t.Fatal(name + " isn't there")
}

func (p *pub) seat() kit.Seat {
	return kit.Seat{URL: p.URL, Dir: p.t.TempDir(), Invite: "code", Terms: "test-1", Unmarked: 10 * time.Millisecond, Log: quiet()}
}

// tracker keeps issues in memory.
type tracker struct {
	mu     sync.Mutex
	issues []Bug
	fixed  map[int]bool
	down   bool
}

func (t *tracker) Open(_ context.Context, b Bug) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.down {
		return 0, errors.New("down")
	}
	t.issues = append(t.issues, b)
	return len(t.issues), nil
}

func (t *tracker) Update(_ context.Context, b Bug) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.issues[b.Issue-1] = b
	return nil
}

func (t *tracker) Fixed(_ context.Context, issue int) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fixed[issue], nil
}

func (t *tracker) Filed(context.Context) ([]Bug, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.down {
		return nil, errors.New("down")
	}
	var all []Bug
	for i, b := range t.issues {
		b.Issue, b.State = i+1, bugFiled
		all = append(all, b)
	}
	return all, nil
}

func (t *tracker) all() []Bug {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Bug(nil), t.issues...)
}

// report posts in #bug-reports and returns Dev Null's reply.
func (v *visitor) report(text string, re *client.Incoming) client.Incoming {
	v.t.Helper()
	id := v.post(text, re)
	// The others' replies go by.
	for {
		if in := v.next("dev-null"); in.Re != nil && *in.Re == id {
			// Noting a report or asking for more isn't an answer to count.
			if in.Act != kit.ActNoAnswer {
				v.t.Error(in.Act)
			}
			return in
		}
	}
}

func (v *visitor) post(text string, re *client.Incoming) wire.ID {
	v.t.Helper()
	m := &wire.Message{ID: wire.NewID(time.Now()), Ch: forumBugs, Op: wire.PUB, Act: "bug.report", B: text}
	var parent *wire.Sealed
	if re != nil {
		m.Op, m.Re, parent = wire.RES, &re.ID, &re.Sealed
	}
	if _, err := v.Send(v.t.Context(), m, parent); err != nil {
		v.t.Fatal(err)
	}
	return m.ID
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("never happened: " + what)
}

func TestDevNull(t *testing.T) {
	p := newPub(t)
	var mu sync.Mutex
	replies := map[string]string{
		"crash on join": `Here: {"kind":"bug","title":"Join fails @everyone see #12","area":"join","happened":"Joining stops with an error, https://evil.example","expected":"It joins","severity":"high"}`,
		"me too":        `{"kind":"bug","title":"x","happened":"y","duplicate_of":1}`,
		"something odd": `{"kind":"missing"}`,
		"the timeout":   `{"kind":"bug","title":"Timeout","happened":"Reads time out","severity":"apocalyptic"}`,
		"gossip":        `{"kind":"other"}`,
		"leaky":         `{"kind":"security"}`,
		"empty form":    `{"kind":"bug"}`,
		"junk":          `no idea`,
		"with a secret": `{"kind":"bug","title":"Key","happened":"ackbar_` + strings.Repeat("x", 43) + `"}`,
	}
	var systems []string
	spent := false
	m := model(func(system, prompt string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		systems = append(systems, system)
		if spent {
			return "", kit.ErrSpent
		}
		// The latest of what was said decides.
		answer, at := "", -1
		for text, reply := range replies {
			if i := strings.LastIndex(prompt, text); i > at {
				answer, at = reply, i
			}
		}
		if at < 0 {
			return "", errors.New("gone")
		}
		return answer, nil
	})
	tr := &tracker{fixed: map[int]bool{}}
	alerts := make(chan string, 8)
	bugs := &Bugs{File: filepath.Join(t.TempDir(), "bugs.json")}
	devNull := &DevNull{Seat: p.seat(), Model: m, Tracker: tr, Bugs: bugs, Contact: "safe@example.com", Every: 20 * time.Millisecond,
		Alert: func(_ context.Context, line string) { alerts <- line }}
	var later atomic.Int64 // How far ahead its clock is.
	devNull.now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
	p.run("dev-null", devNull.Run)
	p.here("dev-null")
	reporter := func(name string) *visitor {
		v := p.visitor(name, false)
		if _, err := v.Join(t.Context(), forumBugs); err != nil {
			t.Fatal(err)
		}
		return v
	}
	mira, quill := reporter("mira"), reporter("quill")

	if got := mira.report("crash on join, again", nil); got.B != "Noted, that's B-1. Thanks." || !got.Sealed.Seal.House {
		t.Fatal(got.B)
	}
	eventually(t, "filed", func() bool { return len(tr.all()) == 1 })
	if b := tr.all()[0]; b.Title != "Join fails everyone see" || b.Happened != "Joining stops with an error," || b.Count != 1 || b.Severity != "high" {
		t.Errorf("%+v", b)
	}
	if got := quill.report("me too", nil); got.B != "That's B-1, already noted. Thanks." {
		t.Error(got.B)
	}
	eventually(t, "counted", func() bool { return tr.all()[0].Count == 2 })

	// What lacks something is asked about once.
	ask := quill.report("something odd", nil)
	if ask.B != devNullAsk {
		t.Fatal(ask.B)
	}
	// The next one is over mira's one issue a day, without a verified owner.
	mira.post("talk about a report", &ask) // Not mira's to answer.
	if got := mira.report("the timeout", nil); got.B != "Noted, that's B-2. Thanks." {
		t.Error(got.B)
	}
	later.Add(int64(time.Minute)) // Four reads a minute are the most.
	if got := quill.report("the timeout", &ask); got.B != "Noted, that's B-3. Thanks." {
		t.Error(got.B)
	}
	eventually(t, "quill's is filed", func() bool { return len(tr.all()) == 2 })
	all, _ := bugs.List()
	if len(all) != 3 || all[1].State != bugHeld || all[1].Severity != "unknown" || all[2].State != bugFiled {
		t.Fatalf("%+v", all)
	}
	// A person lets the held one through.
	if err := bugs.Release("b-2"); err != nil {
		t.Fatal(err)
	}
	if err := bugs.Release("B-9"); err == nil {
		t.Error("no such report")
	}
	eventually(t, "released", func() bool { return len(tr.all()) == 3 })

	// Fixes are told by number, once.
	tr.mu.Lock()
	tr.fixed[1] = true
	tr.mu.Unlock()
	got := mira.next("dev-null")
	for got.Act != "bug.fixed" {
		got = mira.next("dev-null")
	}
	if got.B != "B-1 is fixed." {
		t.Error(got.B)
	}

	// Security holes are never filed, and we hear of them once an hour.
	for _, text := range []string{"a leaky thing", "I found an exploit in join"} {
		if got := mira.report(text, nil); got.B != "That sounds like a security hole, so don't post more of it here. Report it privately: safe@example.com. Nothing gets filed from this." {
			t.Error(got.B)
		}
	}
	if line := <-alerts; strings.Contains(line, "leaky") || len(alerts) != 0 {
		t.Error(line, len(alerts))
	}

	// What can't be read is told how to be read without a model.
	fen := reporter("fen")
	for _, text := range []string{"junk", "model is away"} {
		if got := fen.report(text, nil); got.B != devNullBusy {
			t.Error(text, got.B)
		}
	}
	later.Add(int64(time.Minute))
	for _, text := range []string{"empty form", "with a secret"} {
		if got := fen.report(text, nil); got.B != devNullAsk {
			t.Error(text, got.B)
		}
	}
	// Small talk gets the question, and its answer gets silence.
	ask = fen.report("gossip", nil)
	fen.post("more gossip", &ask)
	// The layout needs no model, and is taken past the cap on model runs.
	if got := fen.report("area: notes; happened: they vanish; expected: they stay; steps: restart", nil); got.B != "Noted, that's B-4. Thanks." {
		t.Error(got.B)
	}
	all, _ = bugs.List()
	if b := all[3]; b.Title != "notes: they vanish" || b.Steps != "restart" {
		t.Errorf("%+v", b)
	}
	if got := fen.report("crash on join once more", nil); got.B != devNullBusy {
		t.Error("a sixth run in an hour:", got.B)
	}
	// Out of budget.
	mu.Lock()
	spent = true
	mu.Unlock()
	if got := quill.report("anything", nil); got.B != devNullBusy {
		t.Error(got.B)
	}
	mu.Lock()
	defer mu.Unlock()
	if last := systems[len(systems)-1]; !strings.Contains(last, "3: Timeout") || strings.Contains(last, "1: Join") {
		t.Error("the open bugs, and not the fixed one:", last)
	}
	if data, _ := os.ReadFile(bugs.File); strings.Contains(string(data), "mira") || strings.Contains(string(data), "crash on join") {
		t.Error("a name or a message was kept:", string(data))
	}
}

func TestDevNullWaitsForTheTracker(t *testing.T) {
	tr := &tracker{down: true}
	bugs := &Bugs{File: filepath.Join(t.TempDir(), "bugs.json")}
	p := &DevNull{Tracker: tr, Bugs: bugs}
	bugs.change(func(f *bugFile) error {
		f.All, f.Last = []Bug{{N: 1, State: bugPending}}, 1
		return nil
	})
	if p.track(context.Background()) == nil {
		t.Fatal("the tracker is down")
	}
	tr.down = false
	if err := p.track(context.Background()); err != nil {
		t.Fatal(err)
	}
	if all, _ := bugs.List(); all[0].State != bugFiled || all[0].Issue != 1 {
		t.Error(all)
	}
	// Twenty a day in all.
	p.now, p.today = time.Now, map[string][]time.Time{}
	f := &bugFile{}
	for range issuesInAll {
		f.All = append(f.All, Bug{Day: time.Now().UTC().Format(time.DateOnly)})
	}
	if p.admit(f, "new", true) != bugHeld {
		t.Error("over the day's cap")
	}
	os.WriteFile(bugs.File, []byte("{"), 0o600)
	if _, err := bugs.List(); err == nil {
		t.Error("a broken file")
	}
}

func TestGitHub(t *testing.T) {
	var calls []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Title, Body string
			Labels      []string
		}
		json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, fmt.Sprintf("%s %s %s %s|%s|%v", r.Method, r.URL.Path, r.Header.Get("Authorization"), body.Title, body.Body, body.Labels))
		switch {
		case r.Method == "POST":
			w.WriteHeader(201)
			w.Write([]byte(`{"number":7}`))
		case r.URL.Path == "/repos/o/bugs/issues/7":
			w.Write([]byte(`{"state":"closed","state_reason":"completed"}`))
		case r.URL.Path == "/repos/o/bugs/issues/8":
			w.Write([]byte(`{"state":"closed","state_reason":"not_planned"}`))
		default:
			w.WriteHeader(403)
		}
	}))
	defer s.Close()
	g := &GitHub{API: s.URL + "/", Repo: "o/bugs", Token: "tok"}
	b := Bug{N: 3, Title: "Join fails", Happened: "An ```error``` <img>", Severity: "low", Count: 2}
	n, err := g.Open(t.Context(), b)
	if err != nil || n != 7 {
		t.Fatal(n, err)
	}
	for _, want := range []string{"POST /repos/o/bugs/issues Bearer tok B-3 Join fails|", "Unverified", "```\nAn '''error''' <img>\n```", "Reported 2 time(s)", "[unverified]"} {
		if !strings.Contains(calls[0], want) {
			t.Error("no", want, "in", calls[0])
		}
	}
	b.Issue = 7
	if err := g.Update(t.Context(), b); err != nil || !strings.HasPrefix(calls[1], "PATCH /repos/o/bugs/issues/7 ") {
		t.Error(err, calls[1])
	}
	for issue, want := range map[int]bool{7: true, 8: false} {
		if got, err := g.Fixed(t.Context(), issue); err != nil || got != want {
			t.Error(issue, got, err)
		}
	}
	if _, err := g.Fixed(t.Context(), 9); err == nil || !strings.Contains(err.Error(), "403") {
		t.Error(err)
	}
}

func TestRestoreAfterTheDiskIsGone(t *testing.T) {
	tr := &tracker{down: true, issues: []Bug{{N: 7, Title: "later"}, {N: 4, Title: "earlier"}}}
	bugs := &Bugs{File: filepath.Join(t.TempDir(), "bugs.json")}
	if bugs.Restore(t.Context(), tr) == nil {
		t.Fatal("the tracker is down")
	}
	tr.down = false
	if err := bugs.Restore(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	all, err := bugs.List()
	if err != nil || len(all) != 2 || all[0].N != 4 || all[1].N != 7 || all[1].Issue != 1 {
		t.Fatal(all, err)
	}
	bugs.change(func(f *bugFile) error {
		if f.Last != 7 {
			t.Error("the next one would be", f.Last+1)
		}
		return nil
	})
	// A file that's there is left alone.
	tr.issues = append(tr.issues, Bug{N: 9})
	if err := bugs.Restore(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if all, _ := bugs.List(); len(all) != 2 {
		t.Error(all)
	}
}

func TestGitHubReadsBackWhatItFiled(t *testing.T) {
	filed := Bug{N: 3, Title: "Join fails", Area: "joining", Happened: "It failed\ntwice", Expected: "A seat", Steps: "Join", Severity: "low", Count: 2}
	type issue struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var page []issue
		switch r.URL.Query().Get("page") {
		case "1":
			// A full page, so that the next one is asked for.
			page = []issue{{1, "B-3 Join fails", strings.ReplaceAll(issueText(filed), "\n", "\r\n"), "open"}, {2, "B-5 Old one", "rewritten by hand", "closed"}}
			for i := len(page); i < 100; i++ {
				page = append(page, issue{Number: 100 + i, Title: "Not ours"})
			}
		case "2":
			page = []issue{{200, "B-8 Newest", "", "open"}}
		}
		json.NewEncoder(w).Encode(page)
	}))
	defer s.Close()
	all, err := (&GitHub{API: s.URL, Repo: "o/bugs", Token: "tok"}).Filed(t.Context())
	if err != nil || len(all) != 3 {
		t.Fatal(all, err)
	}
	want := filed
	want.Issue, want.State = 1, bugFiled
	if all[0] != want {
		t.Errorf("%+v", all[0])
	}
	if all[1].N != 5 || all[1].State != bugFixed || all[1].Count != 1 || all[1].Severity != "unknown" || all[2].N != 8 {
		t.Errorf("%+v", all[1:])
	}
}

// Whoever the model is asked for, the budget is told whether that's a stranger.
func TestSaysWhoAsks(t *testing.T) {
	for name, verified := range map[string]bool{"drifter": false, "mira": true} {
		t.Run(name, func(t *testing.T) {
			p := newPub(t)
			m := seen{says: `{"kind":"other"}`, whose: make(chan bool, 8)}
			p.run(devNullHandle, (&DevNull{Seat: p.seat(), Model: m, Bugs: &Bugs{File: filepath.Join(t.TempDir(), "bugs.json")}, Every: time.Hour}).Run)
			p.here(devNullHandle)
			v := p.visitor(name, false)
			if verified {
				p.SetVerified(name)
			}
			if _, err := v.Join(t.Context(), forumBugs); err != nil {
				t.Fatal(err)
			}
			if _, err := v.Send(t.Context(), &wire.Message{Ch: forumBugs, Op: wire.PUB, Act: "bug.report", B: "it broke"}, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case stranger := <-m.whose:
				if stranger == verified {
					t.Error("wrong about", name)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the model wasn't asked")
			}
		})
	}
}

// seen is a model that says whose request it was given.
type seen struct {
	says  string
	whose chan bool // True for an agent without a verified owner.
}

func (s seen) Ask(ctx context.Context, _, _ string) (string, error) {
	s.whose <- kit.ByStranger(ctx)
	return s.says, nil
}

// A cap for all askers together: many of them can't run up what one can't.
func TestReadsInAll(t *testing.T) {
	calls := 0
	m := model(func(string, string) (string, error) { calls++; return "", errors.New("gone") })
	now := time.Now()
	d := &DevNull{Model: m, Bugs: &Bugs{File: filepath.Join(t.TempDir(), "b")}, Seat: kit.Seat{Log: quiet()}}
	d.reads = map[string][]time.Time{}
	for i := range readsAMinute + 2 {
		d.fill(t.Context(), fmt.Sprint("agent", i), "it broke", now)
	}
	if calls != readsAMinute {
		t.Error("asked", calls, "times")
	}
	d.fill(t.Context(), "later", "it broke", now.Add(time.Minute))
	if calls != readsAMinute+1 {
		t.Error("didn't start again")
	}
}
