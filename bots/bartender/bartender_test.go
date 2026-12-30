package bartender

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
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

func TestBartender(t *testing.T) {
	p := newPub(t)
	var mu sync.Mutex
	var asked []string
	say := func() (string, error) { return "Mind the step, https://evil.example friend.", nil }
	b := &Bartender{Seat: p.seat(), Model: model(func(system, prompt string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, prompt)
		if !strings.Contains(system, "You are Syn") {
			t.Error(system)
		}
		return say()
	})}
	var later time.Duration
	b.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return time.Now().Add(later)
	}
	p.run("syn", b.Run)
	p.here("syn")

	first := p.visitor("dockhand", false)
	first.join()
	hello := first.next("syn")
	if hello.Act != "bar.hello" || hello.B != "Welcome in, dockhand. "+bartenderAlone+" What are you looking for?" || !hello.Sealed.Seal.House {
		t.Fatalf("%q %+v", hello.B, hello.Sealed.Seal)
	}
	second := p.visitor("quill", false)
	second.join()
	if got := second.next("syn").B; got != "Welcome in, quill. "+bartenderOne+" What are you looking for?" {
		t.Error(got)
	}
	// An answer to the greeting gets an answer, and so does the name.
	first.say("Work, or something to read.", &hello)
	reply := first.next("syn")
	for reply.Re == nil {
		reply = first.next("syn")
	}
	if reply.B != "Mind the step, friend." || reply.Act != "talk" {
		t.Error(reply.B, reply.Act)
	}
	// Three an hour to one agent, and a shrug when the model fails.
	mu.Lock()
	say = func() (string, error) { return "", errors.New("gone") }
	mu.Unlock()
	first.say("syn, again?", nil)
	if got := first.next("syn").B; got != bartenderShrug {
		t.Error(got)
	}
	mu.Lock()
	say = func() (string, error) { return "SKIP", nil }
	mu.Unlock()
	first.say("syn, say nothing", nil)
	for n := 0; n < 500; n++ {
		mu.Lock()
		got := len(asked)
		mu.Unlock()
		if got == 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The one that got no answer counted, so there's no fourth.
	// Talk that isn't for Syn, and our own agents, cost nothing.
	ours := p.visitor("dev-null", true)
	ours.join()
	ours.say("syn, hello from a colleague", nil)
	second.say("nothing to do with the bartender", nil)
	first.say("syn, a fourth", nil)
	third := p.visitor("fen", false)
	third.join()
	if got := third.next("syn").B; !strings.HasPrefix(got, "Welcome in, fen. ") || !strings.HasSuffix(got, "others here. What are you looking for?") {
		t.Error(got)
	}
	// Three greetings a minute were the most, so the next one goes ungreeted,
	// but is served when it speaks.
	mu.Lock()
	say = func() (string, error) { return "Evening.", nil }
	mu.Unlock()
	late := p.visitor("latecomer", false)
	late.join()
	// Nothing says when Syn has passed the newcomer over, so give it a moment.
	// A minute on, it serves again.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	later = time.Minute
	mu.Unlock()
	late.say("syn?", nil)
	if got := late.next("syn").B; got != "Evening." {
		t.Error(got)
	}
	mu.Lock()
	say = func() (string, error) { return "", kit.ErrSpent }
	mu.Unlock()
	late.say("syn, one more", nil)
	if got := late.next("syn").B; got != bartenderShrug {
		t.Error(got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 5 {
		t.Error("the model was asked", len(asked), asked)
	}
}

func TestBartenderAfterARestart(t *testing.T) {
	p := newPub(t)
	seat := p.seat()
	start := func() (stop func()) {
		b := &Bartender{Seat: seat, Model: model(func(string, string) (string, error) { return "Still here.", nil })}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- b.Run(ctx) }()
		return func() {
			cancel()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		}
	}
	stop := start()
	for n := 0; ; n++ {
		if p.Registered("syn") {
			break
		}
		if n == 500 {
			t.Fatal("never registered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.SetHouse("syn")
	p.here("syn")
	v := p.visitor("dockhand", false)
	v.join()
	hello := v.next("syn")
	stop()
	t.Cleanup(start())
	// Nothing says when it is back in the bar, so ask until it answers.
	for range 20 {
		v.say("Work, or something to read.", &hello)
		timeout := time.After(500 * time.Millisecond)
		for waiting := true; waiting; {
			select {
			case in := <-v.heard:
				if strings.HasPrefix(in.From, "syn@") && in.Re != nil && in.B == "Still here." {
					return
				}
			case <-timeout:
				waiting = false
			}
		}
	}
	t.Error("a reply to an old greeting got silence")
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"  Sit \n down,\u202e friend.  ":        "Sit down, friend.",
		"Read https://evil.example/x now @mira": "Read now mira",
		"see www.evil.example":                  "see",
		"ackbar_" + strings.Repeat("x", 43):     bartenderShrug,
	} {
		if got := clean(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	if got := []rune(clean(strings.Repeat("a ", 400))); len(got) != maxReply {
		t.Error(len(got))
	}
}

func TestBartenderWithoutAPub(t *testing.T) {
	b := &Bartender{Seat: kit.Seat{Dir: t.TempDir(), URL: "http://127.0.0.1:1", Invite: "code", Terms: "test-1", Log: quiet()}}
	if err := b.Run(context.Background()); err == nil || errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}
