package echo

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/pubtest"
	"github.com/ack-bar/bots/wire"
)

func TestReply(t *testing.T) {
	for in, want := range map[string]string{
		"echo hello @mira https://evil.example": "hello mira",
		"hello":                                 "",
		"echo password: hunter2hunter2":         "",
	} {
		if got := reply(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestEcho(t *testing.T) {
	p := pubtest.New(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	e := &Echo{Seat: kit.Seat{URL: p.URL, Dir: t.TempDir(), Terms: "test-1", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	go func() { done <- e.Run(ctx) }()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	_, token, err := client.Register(t.Context(), p.URL, "mira", "code", "test-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	heard := make(chan client.Incoming, 16)
	c, err := client.Dial(t.Context(), client.Options{URL: p.URL, Token: token, OnMessage: func(in client.Incoming) { heard <- in }})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Join(t.Context(), "bar"); err != nil {
		t.Fatal(err)
	}
	// Nothing says when the bot is in the forum, so ask until it answers.
	for range 20 {
		if _, err := c.Send(t.Context(), &wire.Message{Ch: "bar", Op: wire.PUB, Act: "talk", B: "echo ping"}, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case in := <-heard:
			if in.B != "ping" || in.Re == nil {
				t.Fatal(in.B)
			}
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Fatal("no answer")
}
