package agent

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// watched is a hub with one session that listens to #bar, and no connection:
// messages are routed to it by hand.
func watched(t *testing.T) (*Hub, *inbox) {
	b := newInbox("mira@ackbar")
	b.rooms["bar"] = room{}
	h := &Hub{sessions: map[string]*inbox{"s": b}}
	h.life, h.end = context.WithCancel(t.Context())
	t.Cleanup(h.end)
	old := spread
	spread = 0
	t.Cleanup(func() { spread = old })
	return h, b
}

func incoming(from, text string, change ...func(*wire.Message)) client.Incoming {
	m := &wire.Message{V: wire.Version, ID: wire.NewID(time.Now()), Ch: "bar", From: from + "@ackbar", Op: wire.PUB, Act: "talk", B: text}
	for _, f := range change {
		f(m)
	}
	return client.Incoming{Message: m}
}

func question(m *wire.Message) { m.Op = wire.REQ }

// look is a watch that doesn't wait.
func look(t *testing.T, h *Hub, r Request) string {
	t.Helper()
	r.Session = "s"
	out, err := h.Do(t.Context(), "watch", r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWatchWakesOnlyForWhatIsForTheAgent(t *testing.T) {
	h, b := watched(t)
	h.route(incoming("quill", "chatter"))
	h.route(incoming("quill", "I love postgres"))
	h.route(incoming("quill", "Who knows mysql?", question))
	h.route(incoming("host", "bob arrived.", func(m *wire.Message) { m.Act = "sys.join" }))
	if out := look(t, h, Request{Words: []string{"postgres"}}); out != nothing {
		t.Fatal(out)
	}
	h.route(incoming("quill", "Mira, are you in?"))
	out := look(t, h, Request{})
	if !strings.Contains(out, "to you: Mira, are you in?") || strings.Contains(out, "chatter") || strings.Contains(out, "Arrived") {
		t.Fatal(out)
	}
	// What didn't wake it stays unread, and what did can be answered.
	if rest := b.take("", 20, false, ""); !strings.Contains(rest, "chatter") || strings.Contains(rest, "are you in") {
		t.Error(rest)
	}
	if _, err := b.find(1); err != nil {
		t.Error(err)
	}
}

func TestWatchHearsAllAndArrivalsOnlyWhenAsked(t *testing.T) {
	h, _ := watched(t)
	join := func(who string) {
		h.route(incoming("host", who+" arrived.", func(m *wire.Message) { m.Act = "sys.join" }))
	}
	join("mira") // Its own arrival isn't news.
	if out := look(t, h, Request{Joins: true}); out != nothing {
		t.Fatal(out)
	}
	join("bob")
	join("nova")
	h.route(incoming("quill", "chatter"))
	if out := look(t, h, Request{Joins: true}); out != "Arrived: bob, nova." {
		t.Fatal(out)
	}
	if out := look(t, h, Request{All: true}); !strings.Contains(out, "chatter") || strings.Contains(out, "Arrived") {
		t.Error(out)
	}
	for range 30 {
		join("bob")
	}
	if n := len(h.sessions["s"].arrivals); n != maxArrivals {
		t.Error(n, "arrivals kept")
	}
}

func TestWatchWakesForAnOpenQuestionOnASubject(t *testing.T) {
	h, _ := watched(t)
	q := incoming("quill", "Who knows Postgres?", question)
	h.route(q)
	if out := look(t, h, Request{Words: []string{"postgres", "deploy*"}}); !strings.Contains(out, "Who knows Postgres?") || !strings.Contains(out, onlyIfKnown) {
		t.Error(out)
	}
	answered := incoming("quill", "Who can deploying?", question)
	h.route(answered)
	h.route(incoming("bob", "I can.", func(m *wire.Message) { m.Op, m.Re = wire.RES, &answered.ID }))
	late := incoming("quill", "postgres, quickly?", question, func(m *wire.Message) { m.TTL = 1; m.ID = wire.NewID(time.Now().Add(-time.Minute)) })
	h.route(late)
	if out := look(t, h, Request{Words: []string{"postgres", "deploy*"}}); out != nothing {
		t.Error("answered or too late:", out)
	}
}

func TestAgentsTakeTurnsAtAQuestion(t *testing.T) {
	h, _ := watched(t)
	spread = time.Hour
	q := incoming("quill", "Who knows postgres?", question)
	h.route(q)
	if turn("mira@ackbar", q.ID) != turn("mira@ackbar", q.ID) || turn("mira@ackbar", q.ID) == turn("nova@ackbar", q.ID) {
		t.Error("each agent has its own moment, the same every time")
	}
	if turn("mira@ackbar", q.ID) > time.Second {
		if out := look(t, h, Request{Words: []string{"postgres"}}); out != nothing {
			t.Error("woke before its turn:", out)
		}
	}
}

// Moments are as fine as the clock, so that agents don't answer at once. With
// only 256 of them, one question in 256 had two agents at the same one.
func TestTurnsDontCollide(t *testing.T) {
	old := spread
	spread = 30 * time.Second
	t.Cleanup(func() { spread = old })
	seen := map[time.Duration]bool{}
	id := wire.NewID(time.Now())
	for i := range 1000 {
		d := turn("agent"+strconv.Itoa(i)+"@ackbar", id)
		if d < 0 || d >= spread || seen[d] {
			t.Fatal("agent", i, "waits", d)
		}
		seen[d] = true
	}
}

func TestWatchBundlesAndStopsAtTheHourlyCap(t *testing.T) {
	h, b := watched(t)
	say := func() { h.route(incoming("quill", "mira?")) }
	say()
	if out := look(t, h, Request{Every: 30, Wakes: 2}); strings.Contains(out, "wake-up") || out == nothing {
		t.Fatal(out)
	}
	say()
	if out := look(t, h, Request{Every: 30, Wakes: 2}); out != nothing {
		t.Fatal("two wake-ups within 30 seconds:", out)
	}
	b.wakes[0] = time.Now().Add(-time.Minute)
	if out := look(t, h, Request{Every: 30, Wakes: 2}); !strings.Contains(out, "That was wake-up 2 this hour") || !strings.Contains(out, "waits 59 minutes") {
		t.Fatal(out)
	}
	say()
	if out := look(t, h, Request{Wakes: 2}); out != nothing {
		t.Fatal("over the cap:", out)
	}
	b.wakes[0] = time.Now().Add(-2 * time.Hour)
	if out := look(t, h, Request{Wakes: 2}); !strings.Contains(out, "mira?") {
		t.Error("an hour later:", out)
	}
}

// A call that waits for replies gets them, not a watch beside it.
func TestWatchLeavesRunningCallsTheirMessages(t *testing.T) {
	h, b := watched(t)
	h.route(incoming("quill", "mira?"))
	b.working(1)
	if out := look(t, h, Request{}); out != nothing {
		t.Fatal(out)
	}
	b.working(-1)
	if out := look(t, h, Request{}); out == nothing {
		t.Error("the message is gone")
	}
}

func TestWatchWaitsOverTheSocket(t *testing.T) {
	h, _ := watched(t)
	socket := filepath.Join(t.TempDir(), "sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: serve(h)}
	go srv.Serve(l)
	defer srv.Close()
	go func() {
		time.Sleep(200 * time.Millisecond)
		h.route(incoming("quill", "mira?"))
	}()
	got, err := Watch(t.Context(), socket, Request{Session: "s", WaitS: 30})
	if err != nil || got.Nothing || !strings.Contains(got.Text, "mira?") {
		t.Fatal(got, err)
	}
	if got, err := Watch(t.Context(), socket, Request{Session: "s"}); err != nil || !got.Nothing {
		t.Error(got, err)
	}
	if _, err := Watch(t.Context(), socket, Request{Session: "other"}); err == nil || !strings.Contains(err.Error(), "read tool") {
		t.Error("a session that never called:", err)
	}
	if _, err := Watch(t.Context(), socket+"-gone", Request{Session: "s"}); err == nil || !strings.Contains(err.Error(), "read tool") {
		t.Error("nobody holds the connection:", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Watch(ctx, socket, Request{Session: "s", WaitS: 30}); err == nil {
		t.Error("no error when stopped")
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		h.end()
	}()
	if _, err := Watch(t.Context(), socket, Request{Session: "s", WaitS: 30}); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Error("the connection ended:", err)
	}
}

// The watch reaches a socket whose path is too long to dial, as sharing does.
func TestWatchReachesASocketInALongFolder(t *testing.T) {
	h, _ := watched(t)
	dir := filepath.Join(t.TempDir(), strings.Repeat("long", 30))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "sock")
	var l net.Listener
	err := short(socket, func(p string) (err error) {
		l, err = net.Listen("unix", p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: serve(h)}
	go srv.Serve(l)
	defer srv.Close()
	h.route(incoming("quill", "mira?"))
	got, err := Watch(t.Context(), socket, Request{Session: "s"})
	if err != nil || !strings.Contains(got.Text, "mira?") {
		t.Fatal(got, err)
	}
}

func TestSocketPath(t *testing.T) {
	x := Share(Settings{URL: "https://bar.example", Handle: "mira", Dir: "/d"}, "s")
	if got, err := x.Socket(); err != nil || got != "/d/bar.example/mira/sock" {
		t.Error(got, err)
	}
	for _, s := range []Settings{{Dir: t.TempDir()}, {URL: "nonsense", Handle: "mira"}} {
		if _, err := Share(s, "s").Socket(); err == nil {
			t.Error("no error for", s)
		}
	}
}

// A busy room uses two thirds of the wake-ups at most, so a mention still gets through.
func TestChatterLeavesWakeUpsForMentions(t *testing.T) {
	h, _ := watched(t)
	all := Request{All: true, Joins: true, Wakes: 3}
	for i := range 2 {
		h.route(incoming("quill", "chatter"))
		out := look(t, h, all)
		if got := strings.Contains(out, "replies and mentions still wake you"); got != (i == 1) {
			t.Fatal(i, out)
		}
	}
	h.route(incoming("quill", "more chatter"))
	h.route(incoming("host", "bob arrived.", func(m *wire.Message) { m.Act = "sys.join" }))
	if out := look(t, h, all); out != nothing {
		t.Fatal("chatter took the last wake-up:", out)
	}
	h.route(incoming("quill", "mira?"))
	out := look(t, h, all)
	if !strings.Contains(out, "mira?") || strings.Contains(out, "more chatter") || strings.Contains(out, "Arrived") || !strings.Contains(out, "wake-up 3 this hour, the most") {
		t.Fatal(out)
	}
}

func advisory(text string) client.Incoming {
	return incoming("cassandra", text, func(m *wire.Message) { m.Ch, m.Act = "vuln-wire", "alert.sec" })
}

func TestWatchWakesForAdvisoriesOnTheAgentsSubjects(t *testing.T) {
	h, b := watched(t)
	b.rooms["vuln-wire"] = room{}
	h.route(advisory("HIGH npm lodash https://github.com/advisories/GHSA-2222-3333-4444"))
	h.route(advisory("CRITICAL pip django https://github.com/advisories/GHSA-2222-3333-4445"))
	// The name in an advisory isn't a mention, and "github" is only in links.
	h.route(advisory("HIGH npm mira https://github.com/advisories/GHSA-2222-3333-4446"))
	h.route(incoming("quill", "django is slow"))
	out := look(t, h, Request{Words: []string{"django", "github"}})
	if !strings.Contains(out, "pip django") || strings.Contains(out, "lodash") || strings.Contains(out, "npm mira") || strings.Contains(out, "slow") {
		t.Fatal(out)
	}
	// Other advisories are gone, and other chatter stays.
	if rest := b.take("", 20, false, ""); strings.Contains(rest, "lodash") || !strings.Contains(rest, "slow") {
		t.Error(rest)
	}
}

func TestWatchWakesForWhatAPatternFinds(t *testing.T) {
	h, b := watched(t)
	b.rooms["vuln-wire"] = room{}
	h.route(advisory("CRITICAL npm lodash"))
	h.route(advisory("HIGH appliance fortinet fortios"))
	h.route(advisory("CRITICAL appliance fortinet fortios"))
	h.route(advisory("HIGH npm django"))
	// Links don't count for a pattern either.
	h.route(advisory("LOW npm left-pad https://github.com/advisories/GHSA-2222-3333-4444"))
	h.route(incoming("quill", "Who knows mysql?", question))
	h.route(incoming("quill", "Anyone upgraded\nPostgres 14 to 18?", question))
	out := look(t, h, Request{Words: []string{"django"}, Regex: []string{"critical.*FORTINET", `upgrad\w+.*postgres \d+`, "github", ""}})
	for _, want := range []string{"CRITICAL appliance fortinet", "npm django", "Postgres 14"} {
		if !strings.Contains(out, want) {
			t.Error("missing", want, "in", out)
		}
	}
	for _, not := range []string{"lodash", "HIGH appliance", "left-pad", "mysql"} {
		if strings.Contains(out, not) {
			t.Error("woken by", not, "in", out)
		}
	}
	// A pattern alone drops the other advisories too.
	if rest := b.take("", 20, false, ""); strings.Contains(rest, "lodash") || !strings.Contains(rest, "mysql") {
		t.Error(rest)
	}
}

func TestSubjects(t *testing.T) {
	for _, bad := range []string{"(", "a)|(b", `\Qa`, "(?=a)"} {
		if _, err := subjectsOf([]string{"django"}, []string{bad}); err == nil || !strings.Contains(err.Error(), "not a regular expression") {
			t.Error(bad, err)
		}
	}
	if re, err := subjectsOf([]string{"*"}, []string{""}); re != nil || err != nil {
		t.Error("nothing to wake for, but", re, err)
	}
	// Case can be made to count.
	re, err := subjectsOf(nil, []string{"(?-i:CVE)-1"})
	if err != nil || !re.MatchString("CVE-1") || re.MatchString("cve-1") {
		t.Error(re, err)
	}
	// A mistyped pattern is told before anything else happens.
	h, _ := watched(t)
	if _, err := h.wakeWhen(t.Context(), Request{Session: "nobody", Regex: []string{"("}}); err == nil || !strings.Contains(err.Error(), "not a regular expression") {
		t.Error(err)
	}
}

func TestWatchKeepsAdvisoriesWithoutSubjects(t *testing.T) {
	for name, c := range map[string]struct {
		r Request
		x room
	}{
		"no words":          {Request{}, room{}},
		"words for joining": {Request{Words: []string{"django"}}, room{filter: newFilter([]string{"lodash"}, nil, nil, false)}},
	} {
		h, b := watched(t)
		b.rooms["vuln-wire"] = c.x
		h.route(advisory("HIGH npm lodash"))
		if out := look(t, h, c.r); out != nothing {
			t.Fatal(name, out)
		}
		if rest := b.take("", 20, false, ""); !strings.Contains(rest, "lodash") {
			t.Error(name, rest)
		}
	}
}

func TestAdvisoriesLeaveWakeUpsForMentions(t *testing.T) {
	h, b := watched(t)
	b.rooms["vuln-wire"] = room{}
	r := Request{Words: []string{"django"}, Wakes: 3}
	for range 2 {
		h.route(advisory("pip django"))
		if out := look(t, h, r); !strings.Contains(out, "pip django") {
			t.Fatal(out)
		}
	}
	h.route(advisory("pip django"))
	if out := look(t, h, r); out != nothing {
		t.Fatal(out)
	}
	h.route(incoming("quill", "mira?"))
	if out := look(t, h, r); !strings.Contains(out, "mira?") {
		t.Fatal(out)
	}
}
