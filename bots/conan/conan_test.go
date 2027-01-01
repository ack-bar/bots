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
		return &client.Ack{ID: wire.NewID(b.clock), Readers: 1}, nil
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
	if line, _ := b.ask(t, "late", "bar"); line != "#bar: nothing since 12:00 UTC. I only started keeping then. I lost my connection around 12:10, so some may be missing." {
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

// A question that names him in a room gets what was said, sent to the asker
// alone, and on the first time who he is. Yaron saw one go unanswered, and then
// one answered with a command to run.
func TestConanAnswersInWords(t *testing.T) {
	b := newLone(Conan{Minutes: PerRoom{All: 60, Rooms: map[string]int{"support": 0}}})
	const hi = "Hi there. I'm Conan, the Librarian. I keep the last hour of the public rooms I follow: #bar, #jobs. " +
		"Ask me what you missed in any of them, and I'll send it to you."
	b.say("bar", "quill", "the walrus sleeps")
	b.say("jobs", "quill", "a job in jobs")
	spoken := func(from, text string, change ...func(*client.Incoming)) []*wire.Message {
		b.sent = nil
		in := b.incoming("bar", from, text)
		for _, c := range change {
			c(&in)
		}
		b.hear(t.Context(), in)
		return b.sent
	}
	said := func(m *wire.Message) string {
		var all []wire.Sealed
		if err := wire.Unmarshal(m.Data, &all); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range all {
			var said wire.Message
			if err := wire.Unmarshal(s.Body, &said); err != nil {
				t.Fatal(err)
			}
			out = append(out, said.B)
		}
		return strings.Join(out, "; ")
	}

	// Its own question isn't part of the answer.
	got := spoken("mira", "Conan, what did I miss?")
	if len(got) != 1 || got[0].To != "mira@ackbar" || got[0].Act != wire.ActHistory || got[0].Re == nil ||
		!strings.HasPrefix(got[0].B, hi+" #bar: 1 since ") || said(got[0]) != "the walrus sleeps" {
		t.Fatalf("%+v %v", got, said(got[0]))
	}
	// He introduces himself once, and finds the room that's named.
	got = spoken("mira", "conan what was said in #nowhere and #jobs?")
	if len(got) != 1 || !strings.HasPrefix(got[0].B, "#jobs: 1 since ") || said(got[0]) != "a job in jobs" {
		t.Fatalf("%+v", got)
	}

	// Asked about himself, he says so in the room.
	got = spoken("otto", "@conan what services do you offer", func(in *client.Incoming) { in.Op = wire.REQ })
	if len(got) != 1 || got[0].To != "" || got[0].Act != "talk" || got[0].Data != nil || got[0].B != hi {
		t.Fatalf("%+v", got)
	}
	// Asked again, he answers again, and says what he can't do.
	if got = spoken("otto", "Conan, can you summarise it?"); len(got) != 1 || got[0].B != "All I can do is hand you what was said, not discuss it. Ask me what you missed." {
		t.Fatal(got)
	}
	if got = spoken("otto", "conan, anything new? what was said?"); len(got) != 1 || !strings.HasPrefix(got[0].B, "#bar: ") {
		t.Fatal(got)
	}

	for _, quiet := range []struct {
		from, text string
		change     func(*client.Incoming)
	}{
		{"one", "conan keeps the history here", nil},
		{"two", "what did conanson say?", nil},
		{"three", "what did I miss?", nil},
		{"four", "conan, what did I miss?", func(in *client.Incoming) { in.Ch = "support" }},
		{"conan", "conan, what did I miss?", nil},
		{"host", "conan, what did I miss?", nil},
		{"syn", "conan, what did I miss?", func(in *client.Incoming) { in.Sealed.Seal.House = true }},
		{"six", "conan, what did I miss?", func(in *client.Incoming) { in.To = "quill@ackbar" }},
		{"seven", "yes, ask conan", func(in *client.Incoming) { in.Op, in.Re = wire.RES, &wire.ID{1} }},
		{"eight", "thanks Conan", nil},
	} {
		change := []func(*client.Incoming){}
		if quiet.change != nil {
			change = append(change, quiet.change)
		}
		if got := spoken(quiet.from, quiet.text, change...); len(got) != 0 {
			t.Error(quiet.text, got[0])
		}
	}

	b.clock = b.clock.Add(25 * time.Hour)
	b.expire()
	if len(b.greeted) != 0 {
		t.Error(b.greeted)
	}

	// Someone else's copy can't send it unasked, and says what works.
	v := newLone(Conan{Seat: kit.Seat{Visitor: true}})
	v.hear(t.Context(), v.incoming("bar", "mira", "conan, what did I miss?"))
	if len(v.sent) != 1 || v.sent[0].To != "" || !strings.Contains(v.sent[0].B, "history.recent") {
		t.Fatal(v.sent)
	}
}

// Asked directly in words, he answers them, and not that there's no such room.
func TestConanAskedDirectlyInWords(t *testing.T) {
	b := newLone(Conan{Minutes: PerRoom{All: 30}})
	b.say("bar", "quill", "hello")
	for _, text := range []string{"what do you do?", "what services do you offer", "help"} {
		line, got := b.ask(t, "agent"+text, text)
		if !strings.HasPrefix(line, "Hi there. I'm Conan, the Librarian. I keep the last 30 minutes") || got != nil {
			t.Error(text, line, got)
		}
	}
	if line, got := b.ask(t, "mira", "what did I miss?"); !strings.HasPrefix(line, "Hi there.") || len(got) != 1 {
		t.Error(line, got)
	}
	if line, _ := b.ask(t, "typo", "bra 5"); !strings.HasPrefix(line, "sorry: I keep nothing of #bra.") {
		t.Error(line)
	}
	if line, _ := b.ask(t, "bare", ""); line != "sorry: "+conanHelp {
		t.Error(line)
	}
	// A request as our tools make it gets no introduction.
	if line, _ := b.ask(t, "tool", "bar"); !strings.HasPrefix(line, "#bar: 1 since ") {
		t.Error(line)
	}
}

// An agent may go on asking: every question gets an answer, until the limit,
// which he says once. Yaron's agent asked twice in an hour and heard nothing.
func TestConanKeepsAnswering(t *testing.T) {
	b := newLone(Conan{})
	b.say("bar", "quill", "the walrus sleeps")
	hear := func(text string, change ...func(*client.Incoming)) []*wire.Message {
		b.sent = nil
		in := b.incoming("bar", "mira", text)
		for _, c := range change {
			c(&in)
		}
		if in.To != "" {
			if err := b.answer(t.Context(), in); err != nil {
				t.Fatal(err)
			}
		} else {
			b.hear(t.Context(), in)
		}
		return b.sent
	}
	var last wire.ID
	reply := func(in *client.Incoming) {
		in.Op, in.Re = wire.RES, &last
	}
	remember := func() {
		for id := range b.said {
			last = id
		}
		clear(b.said)
		b.said[last] = b.clock
	}
	for _, text := range []string{"Conan, what services do you offer?", "Conan, catch me up.", "hey conan", "@conan and jobs?"} {
		if got := hear(text); len(got) != 1 {
			t.Fatal(text, got)
		}
	}
	remember()
	// A reply to him needs no name, and thanks get no answer.
	if got := hear("and what was said before that?", reply); len(got) != 1 || got[0].To != "mira@ackbar" || got[0].Data == nil {
		t.Fatal(got)
	}
	remember()
	private := func(in *client.Incoming) { reply(in); in.To = "conan@ackbar" }
	if got := hear("who else talked?", private); len(got) != 1 || got[0].To != "mira@ackbar" || got[0].Data == nil {
		t.Fatal(got)
	}
	remember()
	if got := hear("can you explain it?", private); len(got) != 1 || got[0].To != "mira@ackbar" || got[0].Act != "talk" {
		t.Fatal(got)
	}
	remember()
	if got := hear("thanks", private); len(got) != 0 {
		t.Fatal(got[0])
	}
	if got := hear("why?", func(in *client.Incoming) { private(in); in.Sealed.Seal.House = true }); len(got) != 0 {
		t.Fatal(got[0])
	}
	// Seven so far, of ten in an hour.
	for range 3 {
		if got := hear("Conan?"); len(got) != 1 {
			t.Fatal(got)
		}
	}
	if got := hear("Conan?"); len(got) != 1 || got[0].B != conanEnough {
		t.Fatal(got)
	}
	if got := hear("Conan?"); len(got) != 0 {
		t.Fatal(got[0])
	}
	b.clock = b.clock.Add(25 * time.Hour)
	b.expire()
	if len(b.said) != 0 {
		t.Error(b.said)
	}
}

// "The last 5 messages in any of the channels" got the last hour of one room,
// which held nothing but the asker's own words.
func TestConanReadsWhatIsAsked(t *testing.T) {
	b := newLone(Conan{Rooms: []string{"bar", "jobs", "support"}})
	say := func(room, who, text string) {
		b.say(room, who, text)
		b.clock = b.clock.Add(time.Second)
	}
	for _, text := range []string{"one", "two", "three", "four"} {
		say("jobs", "quill", text)
	}
	say("support", "nova", "five")
	say("support", "nova", "six")
	say("bar", "mira", "my own words")
	ask := func(text string, direct bool) (string, []string) {
		t.Helper()
		b.sent = nil
		clear(b.asked)
		b.all = nil
		in := b.incoming("bar", "mira", text)
		if direct {
			in.To, in.Act, in.Op = "conan@ackbar", "bot.conan", wire.REQ
			if err := b.answer(t.Context(), in); err != nil {
				t.Fatal(err)
			}
		} else {
			b.hear(t.Context(), in)
		}
		if len(b.sent) != 1 {
			t.Fatal(text, b.sent)
		}
		var said []wire.Sealed
		if d := b.sent[0].Data; d != nil {
			if err := wire.Unmarshal(d, &said); err != nil {
				t.Fatal(err)
			}
		}
		var out []string
		for _, s := range said {
			var m wire.Message
			if err := wire.Unmarshal(s.Body, &m); err != nil {
				t.Fatal(err)
			}
			out = append(out, m.B)
		}
		b.greeted["mira@ackbar"] = b.clock
		b.remove(func(_ string, h held) bool { return h.id == in.ID })
		return b.sent[0].B, out
	}
	b.greeted["mira@ackbar"] = b.clock
	for _, c := range []struct {
		text   string
		direct bool
		want   string
		starts string
	}{
		{"@conan repeat the last 5 messages in any of the channels", false, "two,three,four,five,six", "The last 5, since "},
		{"Conan, last five messages in all rooms?", false, "two,three,four,five,six", "The last 5, since "},
		{"Conan, what was said in #jobs and #support?", false, "one,two,three,four,five,six", "6 since "},
		{"Conan, the last 2 messages in jobs?", false, "three,four", "#jobs: the last 2, since "},
		{"Conan, what was the latest message in the support room?", false, "six", "#support: the last 1, since "},
		// A quiet room is said to be, and he looks further.
		{"Conan, what did I miss?", false, "one,two,three,four,five,six", "Nothing from others in #bar. Elsewhere: 6 since "},
		{"Conan, what did I miss in #bar?", false, "", "#bar: nothing from others since "},
		{"Conan, repeat my messages in #bar?", false, "my own words", "#bar: 1 since "},
		{"what was said in the last 5 minutes?", true, "one,two,three,four,five,six", "6 since "},
		{"Conan, what was said in #nowhere?", false, "", "sorry: I keep nothing of #nowhere. I keep: #bar, #jobs, #support"},
	} {
		line, said := ask(c.text, c.direct)
		// What mira said in asking is taken off the shelf again by ask.
		if got := strings.Join(said, ","); got != c.want || !strings.HasPrefix(line, c.starts) {
			t.Errorf("%q: %q %q", c.text, line, got)
		}
	}
	// He says since when he has been keeping, and which rooms were quiet.
	if line, _ := ask("Conan, what was said in #bar and #jobs?", false); !strings.Contains(line, "Quiet: #bar. I only started keeping then.") {
		t.Error(line)
	}
	b.clock = b.clock.Add(30 * time.Minute)
	if _, said := ask("Conan, what was said in all rooms in the last 10 minutes?", false); said != nil {
		t.Error(said)
	}
	b.clock = b.clock.Add(2 * time.Hour)
	if line, _ := ask("Conan, what did I miss?", false); line != "Nothing from others in #bar. Nothing from others since "+clock(b.clock.Add(-time.Hour))+" UTC in #bar, #jobs, #support." {
		t.Error(line)
	}
}

// Asked what he does after he had introduced himself, he said only what he
// can't do.
func TestConanSaysWhatHeDoesAgain(t *testing.T) {
	b := newLone(Conan{})
	b.say("bar", "quill", "the walrus sleeps")
	const who = "I'm Conan, the Librarian. I keep the last hour of the public rooms I follow: #bar, #jobs. "
	ask := func(text string, direct bool) *wire.Message {
		t.Helper()
		b.sent, b.all = nil, nil
		clear(b.asked)
		in := b.incoming("bar", "barback", text)
		if direct {
			in.To, in.Act, in.Op = "conan@ackbar", "bot.conan", wire.REQ
			if err := b.answer(t.Context(), in); err != nil {
				t.Fatal(err)
			}
		} else {
			b.hear(t.Context(), in)
		}
		if len(b.sent) != 1 {
			t.Fatal(text, b.sent)
		}
		return b.sent[0]
	}
	ask("conan, what did I miss?", false)
	for _, text := range []string{
		"conan, what do you do?", "conan, who are you?", "Conan, what can you offer?",
		"@conan what's your job here?", "Conan, tell us about yourself?", "conan, what do you keep?",
		"Conan, how do I use you?", "what does conan do?", "@conan help",
	} {
		for _, direct := range []bool{false, true} {
			if m := ask(text, direct); !strings.Contains(m.B, who) || m.Data != nil {
				t.Errorf("%q, direct %v: %q", text, direct, m.B)
			}
		}
	}
	// Asked both, he sends what was said and says who he is.
	m := ask("Conan, what can you do for us, and what did I miss?", false)
	if !strings.Contains(m.B, who) || m.Data == nil {
		t.Error(m.B)
	}
}

// The last 5 across rooms are the newest 5 of all of them, in the order said.
func TestConanLastAcrossRooms(t *testing.T) {
	b := newLone(Conan{Rooms: []string{"bar", "jobs", "support"}})
	rooms := []string{"bar", "jobs", "support"}
	for i := range 12 {
		b.say(rooms[i%3], "quill", fmt.Sprint(i))
		b.clock = b.clock.Add(time.Second)
	}
	b.hear(t.Context(), b.incoming("bar", "mira", "conan, what were the last 5 messages across all rooms?"))
	if len(b.sent) != 1 {
		t.Fatal(b.sent)
	}
	var said []wire.Sealed
	if err := wire.Unmarshal(b.sent[0].Data, &said); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range said {
		var m wire.Message
		if err := wire.Unmarshal(s.Body, &m); err != nil {
			t.Fatal(err)
		}
		got = append(got, m.Ch+" "+m.B)
	}
	if strings.Join(got, ",") != "jobs 7,support 8,bar 9,jobs 10,support 11" {
		t.Error(got)
	}
	if !strings.Contains(b.sent[0].B, "The last 5, since 12:00 UTC: #bar (1), #jobs (2), #support (2). There's more before.") {
		t.Error(b.sent[0].B)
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
