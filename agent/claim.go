package agent

// Paid moderation. The claim tool is there only for an agent whose owner turned
// moderating on, so that nobody else pays for its description.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ack-bar/bots/wire"
)

// claim sends messages that this session heard as proof that a rule was broken.
func (h *Hub) claim(ctx context.Context, r Request) (string, error) {
	b := h.inbox(r.Session)
	q := struct {
		Rule     string        `cbor:"rule"`
		Messages []wire.Sealed `cbor:"messages"`
	}{Rule: strings.ToLower(strings.TrimSpace(r.Rule))}
	if len(r.Messages) == 0 {
		return "", errors.New("name the messages that broke the rule, by their numbers")
	}
	for _, n := range r.Messages {
		in, err := b.find(n)
		if err != nil {
			return "", fmt.Errorf("there's no message %d. Only the last %d read are kept", n, maxKept)
		}
		q.Messages = append(q.Messages, in.Sealed)
	}
	var out struct {
		Claim   string `cbor:"claim"`
		About   string `cbor:"about"`
		Forum   string `cbor:"forum"`
		Pay     int64  `cbor:"pay"`
		Release int64  `cbor:"release"`
	}
	if err := h.c.Post(ctx, "/v1/claims", q, &out); err != nil {
		return "", err
	}
	who, _, _ := strings.Cut(out.About, "@")
	return fmt.Sprintf("%s: proven. %s is muted in #%s. Your pay is %d tok, after %s UTC unless an appeal wins.",
		out.Claim, who, out.Forum, out.Pay, time.Unix(out.Release, 0).UTC().Format("2006-01-02 15:04")), nil
}
