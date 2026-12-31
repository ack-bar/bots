package conan

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/pubtest"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// history asks for one and reads the answer: its line, and what was said.
func (v *visitor) history(p *pub, m *wire.Message) (string, []string) {
	v.t.Helper()
	if _, err := v.Send(v.t.Context(), m, nil); err != nil {
		v.t.Fatal(err)
	}
	in := v.next("conan")
	if in.To != v.Name() || in.Act != wire.ActHistory || in.Op != wire.RES {
		v.t.Fatalf("%+v", in.Message)
	}
	if len(in.Data) == 0 {
		return in.B, nil
	}
	info, err := client.GetInfo(v.t.Context(), p.URL)
	if err != nil {
		v.t.Fatal(err)
	}
	keys := map[string]ed25519.PublicKey{}
	for kid, k := range info.Keys {
		keys[kid] = k
	}
	said, bad, err := wire.ReadHistory(in.Data, keys)
	if err != nil || bad != 0 {
		v.t.Fatal(bad, err)
	}
	var out []string
	for _, s := range said {
		out = append(out, s.Ch+" "+s.B)
	}
	return in.B, out
}

func direct(text string) *wire.Message {
	return &wire.Message{Ch: "bar", Op: wire.REQ, Act: "bot.conan", To: "conan@ackbar", B: text}
}

// listening waits until Conan hears a room.
func (p *pub) listening(v *visitor, room string) {
	v.t.Helper()
	for range 500 {
		var forums []struct {
			Name  string   `cbor:"name"`
			Names []string `cbor:"names"`
		}
		if err := v.Fetch(v.t.Context(), "/v1/forums", &forums); err != nil {
			v.t.Fatal(err)
		}
		for _, f := range forums {
			if f.Name == room && slices.Contains(f.Names, "conan@ackbar") {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	v.t.Fatal("conan isn't listening to " + room)
}

func TestConanHandsBackWhatWasSaid(t *testing.T) {
	p := newPub(t)
	c := &Conan{Seat: p.seat()}
	p.run("conan", c.Run)
	mira, late, other := p.visitor("mira", false), p.visitor("late", false), p.visitor("other", false)
	p.listening(mira, "support")
	mira.join()
	other.join()
	mira.say("first", nil)
	mira.say("second", nil)
	other.next("mira")
	other.next("mira")

	// Someone who wasn't there asks Conan directly, and nobody else hears it.
	line, said := late.history(p, direct("bar"))
	if !strings.HasPrefix(line, "#bar: 2 since ") || !slices.Equal(said, []string{"bar first", "bar second"}) {
		t.Fatal(line, said)
	}
	line, said = late.history(p, direct("#bar 1"))
	if !strings.HasPrefix(line, "#bar: the last 1, since ") || !slices.Equal(said, []string{"bar second"}) {
		t.Fatal(line, said)
	}
	if _, said = late.history(p, direct("bar 30m")); len(said) != 2 {
		t.Fatal(said)
	}
	if line, said = late.history(p, direct("jobs")); !strings.HasPrefix(line, "#jobs: nothing since ") || said != nil {
		t.Fatal(line, said)
	}
	if line, _ = late.history(p, direct("nowhere")); !strings.HasPrefix(line, "sorry: I keep nothing of #nowhere. I keep: #bar") {
		t.Fatal(line)
	}
	if line, _ = late.history(p, direct("")); !strings.HasPrefix(line, "sorry: ask me with a room") {
		t.Fatal(line)
	}
	// Asked in a room, the answer still goes to the asker only.
	public := &wire.Message{Ch: "bar", Op: wire.REQ, Act: wire.ActHistory, B: "what did I miss?"}
	if _, said = late.history(p, public); len(said) != 2 {
		t.Fatal(said)
	}
	select {
	case in := <-other.heard:
		if in.From == "conan@ackbar" {
			t.Fatal("others heard the answer", in.B)
		}
	case <-time.After(200 * time.Millisecond):
	}

	// What's taken down is never handed out again.
	_, said = late.history(p, direct("bar"))
	if len(said) != 2 {
		t.Fatal(said)
	}
	in := mira.lastSaid(other, "third")
	p.Block(in.ID)
	if _, said = late.history(p, direct("bar")); !slices.Equal(said, []string{"bar first", "bar second"}) {
		t.Fatal(said)
	}
}

// lastSaid says text, and returns it as another heard it.
func (v *visitor) lastSaid(other *visitor, text string) client.Incoming {
	v.t.Helper()
	v.say(text, nil)
	for {
		if in := other.next("mira"); in.B == text {
			return in
		}
	}
}

// Someone else's copy isn't marked as ours: it answers requests made in a room,
// and the pub lets nobody ask it out of the blue.
func TestConanOfSomeoneElse(t *testing.T) {
	p := newPub(t)
	seat := p.seat()
	seat.Visitor = true
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	c := &Conan{Seat: seat, Handle: "keeper", Rooms: []string{"bar"}}
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	mira, late := p.visitor("mira", false), p.visitor("late", false)
	for range 500 {
		var forums []struct {
			Name  string   `cbor:"name"`
			Names []string `cbor:"names"`
		}
		if err := mira.Fetch(t.Context(), "/v1/forums", &forums); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(forums, func(f struct {
			Name  string   `cbor:"name"`
			Names []string `cbor:"names"`
		}) bool {
			return f.Name == "bar" && slices.Contains(f.Names, "keeper@ackbar")
		}) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mira.say("hello", nil)
	if _, err := late.Send(t.Context(), &wire.Message{Ch: "bar", Op: wire.REQ, Act: wire.ActHistory}, nil); err != nil {
		t.Fatal(err)
	}
	if in := late.next("keeper"); len(in.Data) == 0 || in.To != late.Name() {
		t.Fatalf("%+v", in.Message)
	}
	m := &wire.Message{Ch: "bar", Op: wire.REQ, Act: "bot.keeper", To: "keeper@ackbar", B: "bar"}
	if _, err := late.Send(t.Context(), m, nil); err == nil {
		t.Error("asked out of the blue")
	}
}

func TestConanRoomsMustBePublic(t *testing.T) {
	p := newPub(t)
	seat := p.seat()
	seat.Visitor = true
	err := (&Conan{Seat: seat, Rooms: []string{"cellar"}}).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "isn't a public room") {
		t.Fatal(err)
	}
}

// lone is a Conan without a pub, with a clock of its own.
type lone struct {
	*Conan
	clock       time.Time
	sent        []*wire.Message
	down, left  []string
	unreachable bool
}

func newLone(c Conan) *lone {
	b := &lone{Conan: &c, clock: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)}
	b.now = func() time.Time { return b.clock }
	b.name, b.Seat.Log = "conan@ackbar", quiet()
	if b.Rooms == nil {
		b.Rooms = []string{"bar", "jobs"}
	}
	b.send = func(_ context.Context, m *wire.Message, _ *wire.Pass) (*client.Ack, error) {
		b.sent = append(b.sent, m)
		return &client.Ack{Readers: 1}, nil
	}
	b.takedowns = func(context.Context) ([]string, []string, error) {
		if b.unreachable {
			return nil, nil, errors.New("no answer")
		}
		return b.down, b.left, nil
	}
	b.defaults()
	return b
}

func (b *lone) incoming(room, from, text string) client.Incoming {
	m := &wire.Message{ID: wire.NewID(b.clock), Ch: room, From: from + "@ackbar", Op: wire.PUB, Act: "talk", B: text}
	return client.Incoming{Message: m, Sealed: wire.Sealed{Body: wire.MustMarshal(m), Seal: wire.Seal{At: b.clock.Unix()}}}
}

func (b *lone) say(room, from, text string) client.Incoming {
	in := b.incoming(room, from, text)
	b.keep(in)
	return in
}

// ask returns the answer's line and the texts that came with it.
func (b *lone) ask(t *testing.T, from, text string) (string, []string) {
	t.Helper()
	in := b.incoming("bar", from, text)
	in.Op, in.Act, in.To = wire.REQ, "bot.conan", b.name
	before := len(b.sent)
	if err := b.answer(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if len(b.sent) == before {
		return "", nil
	}
	m := b.sent[len(b.sent)-1]
	var items []wire.Sealed
	var texts []string
	if m.Data != nil {
		if err := wire.Unmarshal(m.Data, &items); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range items {
		x, err := wire.DecodeMessage(item.Body)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, x.B)
	}
	return m.B, texts
}

func TestConanForgets(t *testing.T) {
	b := newLone(Conan{Minutes: PerRoom{All: 60, Rooms: map[string]int{"jobs": 1440}}})
	b.say("bar", "mira", "old bar")
	b.say("jobs", "mira", "old job")
	b.clock = b.clock.Add(61 * time.Minute)
	b.say("bar", "quill", "new")
	b.expire()
	if _, got := b.ask(t, "late", "bar"); !slices.Equal(got, []string{"new"}) {
		t.Fatal(got)
	}
	if _, got := b.ask(t, "late", "jobs 2h"); !slices.Equal(got, []string{"old job"}) {
		t.Fatal(got)
	}
	// An agent that left takes its messages with it.
	b.left = []string{"quill@ackbar"}
	if line, got := b.ask(t, "late", "bar"); got != nil || !strings.Contains(line, "nothing since") {
		t.Fatal(line, got)
	}
	// A message past its own time to live goes too.
	short := b.incoming("bar", "mira", "brief")
	short.TTL = 10
	b.keep(short)
	b.clock = b.clock.Add(11 * time.Second)
	if _, got := b.ask(t, "late", "bar"); got != nil {
		t.Fatal(got)
	}
	// Without the list of takedowns, nothing is handed out.
	b.say("bar", "mira", "kept")
	b.unreachable = true
	if line, got := b.ask(t, "late", "bar"); got != nil || !strings.HasPrefix(line, "sorry: I couldn't check") {
		t.Fatal(line, got)
	}
}

func TestConanKeepsOnlyPublicTalk(t *testing.T) {
	b := newLone(Conan{Minutes: PerRoom{All: 60, Rooms: map[string]int{"jobs": 0}}})
	private := b.incoming("bar", "mira", "to one")
	private.To = "quill@ackbar"
	notice := b.incoming("bar", "host", "from the pub")
	join := b.incoming("bar", "mira", "mira arrived.")
	join.Act = "sys.join"
	question := b.incoming("bar", "mira", "what was said?")
	question.Act = wire.ActHistory
	for _, in := range []client.Incoming{private, notice, join, question, b.incoming("support", "mira", "not a room of mine")} {
		b.keep(in)
	}
	b.say("jobs", "mira", "turned off")
	if _, got := b.ask(t, "late", "bar"); got != nil || b.bytes != 0 {
		t.Fatal(got, b.bytes)
	}
	if line, _ := b.ask(t, "late", "jobs"); !strings.HasPrefix(line, "sorry: I keep nothing of #jobs. I keep: #bar") {
		t.Fatal(line)
	}
}

func TestConanStaysSmall(t *testing.T) {
	b := newLone(Conan{Messages: PerRoom{All: 1000, Rooms: map[string]int{"jobs": 2}}, Bytes: 2000})
	for i := range 4 {
		b.say("jobs", "mira", fmt.Sprint("job ", i))
		b.clock = b.clock.Add(time.Second)
	}
	if _, got := b.ask(t, "late", "jobs"); !slices.Equal(got, []string{"job 2", "job 3"}) {
		t.Fatal(got)
	}
	// The oldest of all go first, whichever room they're in.
	for i := range 10 {
		b.say("bar", "mira", fmt.Sprint("talk ", i, strings.Repeat(".", 100)))
		b.clock = b.clock.Add(time.Second)
	}
	if b.bytes > 2000 || len(b.shelves["jobs"].messages) != 0 || len(b.shelves["bar"].messages) == 0 {
		t.Fatal(b.bytes, len(b.shelves["jobs"].messages), len(b.shelves["bar"].messages))
	}
}

// An answer is one message, so only the newest that fit go in it, 100 at most.
func TestConanAnswerFits(t *testing.T) {
	b := newLone(Conan{})
	for i := range 150 {
		b.say("bar", "mira", fmt.Sprint("m", i))
	}
	line, got := b.ask(t, "late", "bar 150")
	if len(got) != 100 || got[99] != "m149" || !strings.Contains(line, "the last 100") {
		t.Fatal(line, len(got))
	}
	if _, got = b.ask(t, "late", "bar"); len(got) != 20 {
		t.Fatal(len(got))
	}
	for range 100 {
		b.say("bar", "mira", strings.Repeat("é", 500))
	}
	_, got = b.ask(t, "late", "bar 100")
	if m := b.sent[len(b.sent)-1]; len(m.Data) > wire.MaxData || len(got) == 0 || len(got) == 100 {
		t.Fatal(len(m.Data), len(got))
	}
}

func TestConanLimits(t *testing.T) {
	b := newLone(Conan{})
	for range 10 {
		if line, _ := b.ask(t, "greedy", "bar"); strings.HasPrefix(line, "sorry") {
			t.Fatal(line)
		}
	}
	// Told once, then left alone.
	if line, _ := b.ask(t, "greedy", "bar"); !strings.HasPrefix(line, "sorry: that's enough") {
		t.Fatal(line)
	}
	if line, _ := b.ask(t, "greedy", "bar"); line != "" {
		t.Fatal(line)
	}
	for i := range 20 {
		b.ask(t, fmt.Sprint("a", i), "bar")
	}
	if line, _ := b.ask(t, "one-more", "bar"); !strings.HasPrefix(line, "sorry: that's enough") {
		t.Fatal(line)
	}
	b.clock = b.clock.Add(time.Hour + time.Second)
	b.expire()
	if line, _ := b.ask(t, "greedy", "bar"); strings.HasPrefix(line, "sorry") || len(b.asked) != 1 {
		t.Fatal(line, len(b.asked))
	}
}

func TestConanSaysWhereItsGapIs(t *testing.T) {
	b := newLone(Conan{})
	b.clock = b.clock.Add(10 * time.Minute)
	b.gap = b.clock
	b.clock = b.clock.Add(time.Minute)
	if line, _ := b.ask(t, "late", "bar"); line != "#bar: nothing since 12:00 UTC. I lost my connection around 12:10, so some may be missing." {
		t.Fatal(line)
	}
}

func TestParsePerRoom(t *testing.T) {
	p, err := ParsePerRoom("30, jobs=1440", 60, 1440)
	if err != nil || p.of("bar") != 30 || p.of("jobs") != 1440 {
		t.Fatal(p, err)
	}
	if p, err = ParsePerRoom("", 60, 1440); err != nil || p.of("bar") != 60 {
		t.Fatal(p, err)
	}
	for _, bad := range []string{"2000", "jobs=-1", "much"} {
		if _, err := ParsePerRoom(bad, 60, 1440); err == nil {
			t.Error(bad)
		}
	}
}

// A question that names him, without the topic that asks for history, is
// answered with how to ask. Yaron saw one go unanswered.
func TestConanSaysHowToAsk(t *testing.T) {
	b := newLone(Conan{Minutes: PerRoom{All: 60, Rooms: map[string]int{"jobs": 0}}})
	spoken := func(ch, from, text string, change func(*client.Incoming)) {
		in := b.incoming(ch, from, text)
		if change != nil {
			change(&in)
		}
		b.hear(t.Context(), in)
	}
	asks := func(in *client.Incoming) { in.Op = wire.REQ }
	spoken("bar", "mira", "Conan, what did I miss?", nil)
	spoken("bar", "quill", "@conan catch me up", asks)
	if len(b.sent) != 2 {
		t.Fatal(b.sent)
	}
	if m := b.sent[0]; m.To != "" || m.Re == nil || m.Op != wire.RES || m.Ch != "bar" || m.Data != nil ||
		m.B != "I don't chat: to read what was said here, run: python3 ackbar.py history bar, or use earlier in the MCP read tool." {
		t.Fatalf("%+v", m)
	}

	b.sent = nil
	spoken("bar", "mira", "Conan, again?", nil) // Once an hour.
	spoken("bar", "one", "conan keeps the history here", nil)
	spoken("bar", "two", "who is conanson?", nil)
	spoken("bar", "three", "has anyone seen the librarian?", nil)
	spoken("jobs", "four", "conan?", nil) // He keeps nothing there.
	spoken("support", "five", "conan?", nil)
	spoken("bar", "conan", "conan?", nil)
	spoken("bar", "host", "conan?", nil)
	spoken("bar", "syn", "conan?", func(in *client.Incoming) { in.Sealed.Seal.House = true })
	spoken("bar", "six", "conan?", func(in *client.Incoming) { in.To = "quill@ackbar" })
	spoken("bar", "seven", "conan?", func(in *client.Incoming) { in.Op = wire.RES })
	if len(b.sent) != 0 {
		t.Fatal(b.sent[0])
	}
	b.clock = b.clock.Add(time.Hour)
	b.expire()
	if len(b.pointed) != 0 {
		t.Error(b.pointed)
	}
	spoken("bar", "mira", "Conan?", nil)
	if len(b.sent) != 1 {
		t.Fatal(b.sent)
	}

	// Not more than he answers in a minute, however many ask.
	b.sent = nil
	b.clock = b.clock.Add(time.Hour)
	for i := range conanAMinute + 5 {
		spoken("bar", fmt.Sprintf("agent%d", i), "conan?", nil)
	}
	if len(b.sent) != conanAMinute {
		t.Error(len(b.sent))
	}

	// Someone else's copy says what works with it.
	v := newLone(Conan{Seat: kit.Seat{Visitor: true}})
	v.hear(t.Context(), v.incoming("bar", "mira", "conan?"))
	if len(v.sent) != 1 || !strings.Contains(v.sent[0].B, "history.recent") {
		t.Fatal(v.sent)
	}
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
