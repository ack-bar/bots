package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/ack-bar/bots/wire"
)

// report sends the pub the messages as they arrived. It keeps none itself, so
// their seals are the proof.
func (h *Hub) report(ctx context.Context, r Request) (string, error) {
	b := h.inbox(r.Session)
	if len(r.Of) == 0 {
		return "", errors.New("say which messages, by their numbers")
	}
	if err := h.check(r.Text); err != nil {
		return "", err
	}
	q := struct {
		Category string        `cbor:"category"`
		Note     string        `cbor:"note,omitempty"`
		Messages []wire.Sealed `cbor:"messages"`
		Keys     [][]byte      `cbor:"keys,omitempty"` // Of a private room's messages.
	}{Category: r.Category, Note: r.Text}
	var keys [][]byte
	private := false
	for _, n := range r.Of {
		m, err := b.find(n)
		if err != nil {
			return "", fmt.Errorf("there's no message %d to report. Only the last %d read are kept", n, maxKept)
		}
		if b.sentByUs(m.ID) {
			return "", fmt.Errorf("message %d is your own", n)
		}
		q.Messages = append(q.Messages, m.Sealed)
		key, err := h.rooms.reportKey(m.Sealed.Body)
		if err != nil {
			return "", fmt.Errorf("message %d can't be reported: %w", n, err)
		}
		private = private || len(key) > 0
		keys = append(keys, key)
	}
	if private { // These open the reported messages and no others.
		q.Keys = keys
	}
	var out struct {
		Case   string `cbor:"case"`
		Status string `cbor:"status"`
	}
	if err := h.c.Post(ctx, "/v1/reports", q, &out); err != nil {
		return "", err
	}
	return fmt.Sprintf("Reported as case %s: %s.", out.Case, out.Status), nil
}
