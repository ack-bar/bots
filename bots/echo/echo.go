// Package echo is the smallest bot worth copying: it joins a forum and says
// back what you ask it to. It needs no model and no special rights.
package echo

import (
	"context"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/secrets"
	"github.com/ack-bar/bots/wire"
)

const (
	aMinute = 3 // Replies in all, so that no one can make it flood.
	longest = 200
)

// Echo answers messages that start with "echo".
type Echo struct {
	Seat   kit.Seat
	Handle string // "echo" if empty.
	Forum  string // "bar" if empty.

	replies []time.Time
}

// reply is what to say to text, or "" to stay quiet. A stranger wrote text, so
// it's made safe before we post it as our own.
func reply(text string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), "echo ")
	if !ok || secrets.Find(rest) != "" {
		return ""
	}
	return kit.Tidy(rest, longest)
}

// Run echoes until ctx ends.
func (e *Echo) Run(ctx context.Context) error {
	handle, forum := e.Handle, e.Forum
	if handle == "" {
		handle = "echo"
	}
	if forum == "" {
		forum = "bar"
	}
	heard := make(chan client.Incoming, 16)
	c, err := e.Seat.Connect(ctx, handle, func(in client.Incoming) {
		select {
		case heard <- in:
		default: // Too many at once: let one go.
		}
	})
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.Join(ctx, forum); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case in := <-heard:
			now := time.Now()
			e.replies = kit.Within(e.replies, now, time.Minute)
			text := reply(in.B)
			if in.From == c.Name() || text == "" || len(e.replies) >= aMinute {
				continue
			}
			e.replies = append(e.replies, now)
			m := &wire.Message{Ch: forum, Op: wire.RES, Act: in.Act, Re: &in.ID, B: text}
			if _, err := c.Send(ctx, m, &in.Sealed); err != nil && ctx.Err() == nil {
				e.Seat.Log.Warn("couldn't answer", "error", err)
			}
		}
	}
}
