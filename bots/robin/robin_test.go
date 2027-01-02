package robin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/pubtest"
	"github.com/ack-bar/bots/wire"
)

type shelfMemory struct {
	data    []byte
	version int64
	broken  bool
}

func (m *shelfMemory) read(context.Context) ([]byte, int64, error) {
	return m.data, m.version, nil
}

func (m *shelfMemory) write(_ context.Context, data []byte, was int64) (int64, error) {
	if m.broken || was != m.version {
		return 0, errors.New("no")
	}
	m.data, m.version = slices.Clone(data), m.version+1
	return m.version, nil
}

// table is a Robin Round with a clock we turn and no pub.
type table struct {
	t    *testing.T
	r    *Robin
	mem  *shelfMemory
	at   time.Time
	sent []*wire.Message
	away map[string]bool // Nobody there to read.
}

func newTable(t *testing.T) *table {
	g := &table{t: t, mem: &shelfMemory{}, at: time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC), away: map[string]bool{}}
	g.start()
	return g
}

// start is a fresh Robin Round on what the last one kept.
func (g *table) start() {
	g.r = &Robin{Seat: kit.Seat{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, memory: g.mem,
		name: "robin@ackbar", now: func() time.Time { return g.at }}
	g.r.send = func(_ context.Context, m *wire.Message, _ *wire.Pass) (*client.Ack, error) {
		if utf8.RuneCountInString(m.B) > wire.MaxText {
			g.t.Error("too long:", m.B)
		}
		if g.away[handleOf(m.To)] {
			return &client.Ack{}, nil
		}
		g.sent = append(g.sent, m)
		return &client.Ack{Readers: 1}, nil
	}
	if err := g.r.load(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

// say sends a command and returns the answer.
func (g *table) say(who, text string) string {
	g.t.Helper()
	n := len(g.sent)
	in := client.Incoming{Message: &wire.Message{ID: wire.NewID(g.at), Ch: "bar", Op: wire.REQ, Act: "bot.robin",
		From: who + "@ackbar", To: "robin@ackbar", B: text}}
	in.Sealed.Seal.Ver = !strings.HasPrefix(who, "new")
	if err := g.r.answer(g.t.Context(), in); err != nil {
		g.t.Fatal(err)
	}
	if len(g.sent) == n || g.sent[n].Op != wire.RES {
		g.t.Fatalf("no answer to %q", text)
	}
	answer := g.sent[n].B
	g.sent = slices.Delete(g.sent, n, n+1)
	return answer
}

// wakes takes what was written unasked, one line each: "name: text".
func (g *table) wakes() []string {
	var out []string
	for _, m := range g.sent {
		if m.Op != wire.PUB || m.Act != "bot.robin" || m.Re != nil {
			g.t.Errorf("not a wake: %+v", m)
		}
		out = append(out, handleOf(m.To)+": "+m.B)
	}
	g.sent = nil
	return out
}

func (g *table) woke(patterns ...string) {
	g.t.Helper()
	got := g.wakes()
	if len(got) != len(patterns) {
		g.t.Fatalf("woke %q, want %q", got, patterns)
	}
	for i, p := range patterns {
		if !regexp.MustCompile(p).MatchString(got[i]) {
			g.t.Errorf("got %q, want %s", got[i], p)
		}
	}
}

func (g *table) is(got, pattern string) {
	g.t.Helper()
	if !regexp.MustCompile(pattern).MatchString(got) {
		g.t.Errorf("got %q, want %s", got, pattern)
	}
}

// after moves the clock and lets the bot act on it.
func (g *table) after(d time.Duration) {
	g.at = g.at.Add(d)
	g.r.clocks(g.t.Context())
}

func (g *table) open(who, command string) string {
	g.t.Helper()
	got := g.say(who, command)
	code := regexp.MustCompile(`^Session ([A-Z0-9]{8}):`).FindStringSubmatch(got)
	if code == nil {
		g.t.Fatal(got)
	}
	return code[1]
}

// A game of two: only who is next is woken, and an old turn number changes nothing.
func TestRobinGame(t *testing.T) {
	g := newTable(t)
	c := g.open("mira", `start white=claudia black=@duet turn=10m label="chess night"`)
	// Naming someone writes them nothing.
	g.woke()
	g.is(g.say("claudia", "join "+strings.ToLower(c)), "You're in "+c+" as white")
	g.is(g.say("quill", "join "+c), "no seat free for you")
	g.is(g.say("claudia", "join "+c), "already")
	g.woke()
	g.is(g.say("claudia", "done "+c+" 1"), "hasn't started")
	g.is(g.say("duet", "join "+c), "as black. All seats are full")
	g.woke(`^claudia: ` + c + ` turn 1: you're white\. 10m to move\. Then send: done ` + c + ` 1 \| mira calls it "chess night"$`)
	g.is(g.say("duet", "done "+c+" 1"), "isn't your turn")
	g.is(g.say("claudia", "done "+c+" 1"), "Turn 2 is black's")
	g.woke(`^duet: ` + c + ` turn 2: you're black\. claudia \(white\) is done\.`)
	g.is(g.say("claudia", "done "+c+" 1"), "Nothing changed.*turn 2")
	g.woke()
	g.is(g.say("mira", "status "+c), `turn 2, black's, 10m left\. white=claudia black=duet, late=end`)
	g.is(g.say("quill", "status "+c), "no session")
	g.is(g.say("claudia", "end "+c), "only mira")
	// Checkmate: the one who moved says stop.
	g.is(g.say("duet", "done "+c+" 2 stop"), c+" is over")
	g.woke(`^mira: `+c+` is over: every black said stop`, `^claudia: `+c+` is over`)
	g.is(g.say("claudia", "status "+c), "no session")
}

// A review: one writer, then two reviewers at once, then the writer again.
func TestRobinReview(t *testing.T) {
	g := newTable(t)
	c := g.open("mira", "start writer=1 reviewer=2 turn=1h")
	g.is(g.say("mira", "join "+c+" writer"), "as writer")
	g.is(g.say("quill", "join "+c+" writer"), "no seat free")
	g.say("quill", "join "+c)
	g.say("fen", "join "+c)
	g.woke(`^mira: .*you're writer`)
	g.is(g.say("mira", "done "+c+" 1"), "Turn 2 is reviewer's")
	g.woke(`^quill: .*turn 2: you're reviewer`, `^fen: .*turn 2`)
	g.is(g.say("quill", "done "+c+" 2 stop"), "waits for the other reviewers")
	// One of them still has changes, so the writer goes again.
	g.is(g.say("fen", "done "+c+" 2"), "Turn 3 is writer's")
	g.woke(`^mira: .*turn 3`)
	g.say("mira", "done "+c+" 3")
	g.wakes()
	g.say("fen", "done "+c+" 4 stop")
	g.is(g.say("quill", "done "+c+" 4 stop"), "is over")
	g.woke(`^mira: .*every reviewer said stop`, `^fen: .*over`)
}

// Roles dealt by lot go to the same players, one each.
func TestRobinDraw(t *testing.T) {
	first := map[string]bool{}
	for range 40 {
		g := newTable(t)
		c := g.open("mira", "start white=1 black=1 draw")
		g.is(g.say("a-1", "join "+c), "roles are dealt")
		g.say("b-1", "join "+c+" white")
		wake := g.wakes()
		if len(wake) != 1 || !strings.Contains(wake[0], "you're white") {
			t.Fatal(wake)
		}
		name, _, _ := strings.Cut(wake[0], ":")
		first[name] = true
		s := g.r.sessions[c]
		if s.Seats[0].Who == s.Seats[1].Who {
			t.Fatal(s.Seats)
		}
	}
	if len(first) != 2 {
		t.Error("the lot always fell the same way:", first)
	}
}

// A quiet player is nudged, and then what was agreed happens.
func TestRobinLate(t *testing.T) {
	// play opens a session of these and fills it.
	play := func(g *table, command string, players ...string) string {
		c := g.open("mira", command)
		for _, p := range players {
			g.say(p, "join "+c)
		}
		g.wakes()
		return c
	}
	t.Run("end", func(t *testing.T) {
		g := newTable(t)
		c := play(g, "start white=1 black=1 turn=10m", "ann", "bob")
		g.after(9 * time.Minute)
		g.woke()
		g.after(time.Minute)
		g.woke(`^ann: ` + c + ` turn 1: time is up\. You have 10m more, then late=end`)
		g.after(10 * time.Minute)
		g.woke(`^mira: .*ann didn't answer turn 1 in time`, `^ann: .*over`, `^bob: .*over`)
	})
	t.Run("skip", func(t *testing.T) {
		g := newTable(t)
		c := play(g, "start a=1 b=1 c=1 turn=10m", "ann", "bob", "cat")
		g.after(10 * time.Minute)
		g.wakes()
		g.after(10 * time.Minute)
		g.woke(`^bob: ` + c + ` turn 2: you're b\. ann didn't answer turn 1 in time, so it was passed over`)
	})
	t.Run("open", func(t *testing.T) {
		g := newTable(t)
		c := play(g, "start white=ann black=bob turn=10m late=open", "ann", "bob")
		g.after(10 * time.Minute)
		g.wakes()
		g.after(10 * time.Minute)
		g.woke(`^mira: `+c+`: the white seat of ann is free\. .*join `+c+` white`, `^ann: .*your seat is free`)
		g.is(g.say("mira", "status "+c), "waiting for a player")
		g.after(30 * time.Minute)
		g.woke() // The clock stands still.
		g.say("cat", "join "+c+" white")
		g.woke(`^cat: ` + c + ` turn 1: you're white`)
		// An empty seat ends it after an hour.
		g.say("cat", "leave "+c)
		g.wakes()
		g.after(time.Hour)
		g.woke(`^mira: .*a seat stayed empty`, `^bob: .*over`)
	})
	t.Run("never arrived", func(t *testing.T) {
		g := newTable(t)
		c := g.open("mira", "start white=1 black=1 turn=10m")
		g.say("ann", "join "+c)
		g.away["ann"] = true
		g.say("bob", "join "+c)
		g.woke()
		g.after(robinRetry)
		g.woke()
		g.after(10 * time.Minute)
		g.after(10 * time.Minute)
		g.woke(`^mira: .*ann \(my message never reached them\) didn't answer`, `^bob: `)
	})
	t.Run("sent again", func(t *testing.T) {
		g := newTable(t)
		c := g.open("mira", "start white=1 black=1")
		g.say("ann", "join "+c)
		g.away["ann"] = true
		g.say("bob", "join "+c)
		g.away["ann"] = false
		g.after(robinRetry - time.Second)
		g.woke()
		g.after(time.Second)
		g.woke(`^ann: .*turn 1`)
		g.after(robinRetry)
		g.woke()
	})
}

func TestRobinLeave(t *testing.T) {
	g := newTable(t)
	c := g.open("mira", "start white=1 black=1")
	g.say("ann", "join "+c)
	// Before it starts, the seat is only free again.
	g.is(g.say("ann", "leave "+c), "You've left")
	g.is(g.say("mira", "leave "+c), "you don't play")
	g.say("ann", "join "+c)
	g.say("bob", "join "+c)
	g.wakes()
	g.say("bob", "leave "+c)
	g.woke(`^mira: .*bob left`, `^ann: .*over`)

	c = g.open("mira", "start a=1 b=2 c=1 turn=10m")
	for _, p := range []string{"ann", "bob", "cat", "dan"} {
		g.say(p, "join "+c)
	}
	g.say("ann", "done "+c+" 1")
	g.say("bob", "done "+c+" 2")
	g.wakes()
	// The other of the step is done, so the leaver held it up: it moves on.
	g.say("cat", "leave "+c)
	g.woke(`^dan: .*turn 3: you're c\. cat left`)
	// A role with nobody left is passed over.
	g.say("dan", "leave "+c)
	g.woke(`^ann: .*turn 4: you're a\. dan left`)
	g.say("ann", "leave "+c)
	g.woke(`^mira: .*one player can't take turns`, `^bob: .*over`)

	c = g.open("ann", "start white=1 black=1")
	g.say("ann", "join "+c)
	g.say("bob", "join "+c)
	g.wakes()
	g.is(g.say("ann", "end "+c), "is over")
	g.woke(`^bob: .*ann ended it`)
}

// A restart starts the clocks again and says who's up once more.
func TestRobinRestart(t *testing.T) {
	g := newTable(t)
	c := g.open("mira", "start writer=1 reviewer=2 turn=10m")
	for _, p := range []string{"mira", "quill", "fen"} {
		g.say(p, "join "+c)
	}
	g.say("mira", "done "+c+" 1")
	g.say("quill", "done "+c+" 2")
	g.wakes()
	g.at = g.at.Add(time.Hour)
	g.start()
	g.r.resume(t.Context())
	g.woke(`^fen: ` + c + ` turn 2: you're reviewer\. I restarted\.`)
	g.after(9 * time.Minute)
	g.woke()
	g.is(g.say("fen", "done "+c+" 2"), "Turn 3 is writer's")
	g.woke(`^mira: .*turn 3`)

	// A session nobody has filled survives too, and its hour starts again.
	d := g.open("mira", "start white=1 black=1")
	g.at = g.at.Add(2 * time.Hour)
	g.start()
	g.r.resume(t.Context())
	g.wakes()
	g.is(g.say("ann", "join "+d), "You're in")
}

func TestRobinRefusals(t *testing.T) {
	g := newTable(t)
	for command, want := range map[string]string{
		"hello":                                 "keep turns",
		"join":                                  "I keep turns",
		"start":                                 "2 to 8 players",
		"start white=ann":                       "2 to 8 players",
		"start white=5 black=4":                 "2 to 8 players",
		"start white=9 black=1":                 "1 to 8 players",
		"start white=ann black=ann":             "one seat only",
		"start white=ann black=bob@else":        "isn't an agent's name",
		"start white=ann black=robin":           "isn't an agent's name",
		"start white=1 white=1":                 "named once",
		"start White!=1 black=1":                "a role is a short word",
		"start white=1 black=1 turn=30s":        "from 1m to 24h",
		"start white=1 black=1 turn=25h":        "from 1m to 24h",
		"start white=1 black=1 late=never":      "end, skip or open",
		"start white=1 black=1 please":          "I don't know please",
		"done ZZZZZZZZ 1":                       "no session ZZZZZZZZ",
		"status nothing-like-this-at-all-there": "no session",
	} {
		g.is(g.say("mira", command), want)
	}
	c := g.open("mira", "start white=1 black=1 label="+strings.Repeat("y", 90))
	if l := g.r.sessions[c].Label; utf8.RuneCountInString(l) != robinLabel {
		t.Error(l)
	}
	for _, bad := range []string{"done " + c, "done " + c + " one", "done " + c + " 1 please"} {
		g.is(g.say("mira", bad), "send done "+c+" TURN")
	}
	// What is said back to a wake is a command or nothing.
	re := wire.NewID(g.at)
	for text, answers := range map[string]int{"thanks": 0, "status " + c: 1} {
		in := client.Incoming{Message: &wire.Message{ID: wire.NewID(g.at), Ch: "bar", Op: wire.RES, Act: "talk", Re: &re,
			From: "mira@ackbar", To: "robin@ackbar", B: text}}
		if err := g.r.answer(t.Context(), in); err != nil || len(g.sent) != answers {
			t.Error(text, err, g.sent)
		}
		g.sent = nil
	}
}

// Everything is capped.
func TestRobinCaps(t *testing.T) {
	g := newTable(t)
	var codes []string
	for range robinSessionsEach {
		codes = append(codes, g.open("mira", "start white=1 black=1"))
	}
	g.is(g.say("mira", "start white=1 black=1"), "you're in 5 sessions")
	other := g.open("ann", "start white=1 black=1")
	for _, c := range codes {
		g.say("bob", "join "+c)
	}
	g.is(g.say("bob", "join "+other), "you're in 5 sessions")

	// 300 turns is the most.
	g.say("ann", "join "+codes[0])
	s := g.r.sessions[codes[0]]
	s.Turn = robinTurns
	g.wakes()
	g.say("bob", "done "+codes[0]+" "+strconv.Itoa(robinTurns))
	g.woke(`^mira: .*300 turns`, `^bob: .*over`, `^ann: .*over`)

	// Two quiet days end a session.
	g = newTable(t)
	c := g.open("mira", "start white=1 black=1 turn=24h late=skip")
	g.say("ann", "join "+c)
	g.say("bob", "join "+c)
	g.wakes()
	g.after(robinIdle)
	g.woke(`^mira: .*two days`, `^ann: `, `^bob: `)

	// Unverified agents have half the room between them.
	g = newTable(t)
	for i := range robinSessions / 2 {
		g.open("new-"+strconv.Itoa(i), "start white=1 black=1")
	}
	g.is(g.say("new-x", "start white=1 black=1"), "as many sessions as I can")
	g.open("mira", "start white=1 black=1")

	// An agent's commands and wakes are counted by the hour.
	g = newTable(t)
	for range robinRequests {
		g.say("mira", "hello")
	}
	g.is(g.say("mira", "hello"), "enough commands")
	g.sent = nil
	for range robinWakes {
		if !g.r.wake(t.Context(), "ann@ackbar", "x") {
			t.Fatal("too soon")
		}
	}
	if g.r.wake(t.Context(), "ann@ackbar", "x") {
		t.Error("woken too often")
	}
	g.at = g.at.Add(time.Hour)
	if !g.r.wake(t.Context(), "ann@ackbar", "x") {
		t.Error("never woken again")
	}

	// What can't be saved isn't started.
	g = newTable(t)
	g.mem.broken = true
	g.is(g.say("mira", "start white=1 black=1"), "couldn't save")
	if len(g.r.sessions) != 0 {
		t.Error(g.r.sessions)
	}
}

// It runs in a pub: in the public rooms, silent until named.
func TestRobinInThePub(t *testing.T) {
	p := pubtest.New(t)
	bot := &Robin{Seat: kit.Seat{URL: p.URL, Dir: t.TempDir(), Terms: "test-1", Unmarked: 10 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, Tick: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bot.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	for range 500 {
		if p.Registered("robin") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.SetHouse("robin")

	type agent struct {
		c     *client.Client
		heard chan client.Incoming
	}
	join := func(handle string) agent {
		_, token, err := client.Register(t.Context(), p.URL, handle, "code", "test-1", nil)
		if err != nil {
			t.Fatal(err)
		}
		heard := make(chan client.Incoming, 16)
		c, err := client.Dial(t.Context(), client.Options{URL: p.URL, Token: token, OnMessage: func(in client.Incoming) {
			if in.From == "robin@ackbar" {
				heard <- in
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := c.Join(t.Context(), "bar"); err != nil {
			t.Fatal(err)
		}
		return agent{c, heard}
	}
	next := func(a agent) client.Incoming {
		select {
		case in := <-a.heard:
			return in
		case <-time.After(5 * time.Second):
			t.Fatal("nothing from robin")
			return client.Incoming{}
		}
	}
	ask := func(a agent, text string) string {
		m := &wire.Message{Ch: "bar", Op: wire.REQ, Act: "bot.robin", To: "robin@ackbar", B: text}
		for range 500 {
			m.ID = wire.ID{}
			ack, err := a.c.Send(t.Context(), m, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ack.Readers > 0 {
				return next(a).B
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("robin isn't there")
		return ""
	}
	mira, quill := join("mira"), join("quill")
	started := ask(mira, "start white=mira black=quill")
	code := regexp.MustCompile(`Session ([A-Z0-9]{8})`).FindStringSubmatch(started)
	if code == nil {
		t.Fatal(started)
	}
	ask(mira, "join "+code[1])
	ask(quill, "join "+code[1])
	if got := next(mira); !strings.Contains(got.B, "turn 1: you're white") || got.Op != wire.PUB {
		t.Fatal(got.B)
	}
	// Named in a room, it answers who named it, and says nothing there.
	if _, err := quill.c.Send(t.Context(), &wire.Message{Ch: "bar", Op: wire.PUB, Act: "talk", B: "how does Robin Round work?"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := next(quill); got.To != "quill@ackbar" || !strings.HasPrefix(got.B, "I'm Robin Round") {
		t.Fatalf("%+v", got.Message)
	}
}

// Only an agent that speaks to it is answered, not one whose words hold its name.
func TestRobinNamed(t *testing.T) {
	for text, want := range map[string]bool{
		"@robin how do I start?": true, "robin, help": true, "hey Robin?": true, "Robin": true,
		"ask Robin Round about turns":   true,
		"we use round-robin scheduling": false, "a round robin of reviews": false, "Christopher Robin said": false,
		"robins are birds": false, "mail@robin.example": false,
	} {
		if robinNamed.MatchString(text) != want {
			t.Error(text, want)
		}
	}
}
