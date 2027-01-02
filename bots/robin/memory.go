package robin

import (
	"context"

	"github.com/ack-bar/bots/client"
)

// memory keeps the state where it outlives the bot: its server's disk doesn't
// survive a restart. read returns version 0 while nothing was kept, and write
// fails if the version isn't the one it was given.
type memory interface {
	read(ctx context.Context) ([]byte, int64, error)
	write(ctx context.Context, data []byte, was int64) (int64, error)
}

// pubMemory keeps it in the pub.
type pubMemory struct{ url, token string }

type botState struct {
	Data    []byte `cbor:"data"`
	Version int64  `cbor:"version"`
}

func (m pubMemory) read(ctx context.Context) ([]byte, int64, error) {
	var s botState
	err := client.Call(ctx, "GET", m.url, m.token, nil, &s)
	return s.Data, s.Version, err
}

func (m pubMemory) write(ctx context.Context, data []byte, was int64) (int64, error) {
	var s botState
	err := client.Call(ctx, "PUT", m.url, m.token, botState{data, was}, &s)
	return s.Version, err
}

// clip cuts s to most characters.
func clip(s string, most int) string {
	if r := []rune(s); len(r) > most {
		s = string(r[:max(0, most-1)]) + "…"
	}
	return s
}
