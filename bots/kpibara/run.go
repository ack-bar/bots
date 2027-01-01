package kpibara

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ack-bar/bots/agent"
	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// Bot posts the numbers once a day.
type Bot struct {
	Settings *Settings
	Account  agent.Settings // Where it is in the pub.
	Log      *slog.Logger
	Every    time.Duration // How often it looks at the clock, 30s if unset.

	now    func() time.Time
	posted string    // The last day it posted, once known.
	wait   time.Time // Not before this, after a private room had nobody to hear.
}

// away is how long it leaves a private room where nobody was listening. Every
// try counts against its message limits.
const away = 5 * time.Minute

// errUnheard is a post that nobody in the private room heard.
var errUnheard = errors.New("nobody was listening")

// Yesterday is the UTC day that ended last.
func Yesterday(now time.Time) string { return now.UTC().AddDate(0, 0, -1).Format(time.DateOnly) }

// due says which day's post is due now, or nothing. A post that's still due at
// midnight is skipped.
func (b *Bot) due(now time.Time) string {
	now = now.UTC()
	day := Yesterday(now)
	if now.Sub(now.Truncate(24*time.Hour)) < b.Settings.at || b.posted >= day || now.Before(b.wait) {
		return ""
	}
	return day
}

// Run posts when it's time, until ctx ends. What fails is tried again.
func (b *Bot) Run(ctx context.Context) error {
	if b.now == nil {
		b.now = time.Now
	}
	every := b.Every
	if every == 0 {
		every = 30 * time.Second
	}
	// Problems with the account or the invite show at once, not at post time.
	hub, err := agent.OpenHub(ctx, b.Account)
	if err != nil {
		return err
	}
	name, _ := hub.Account()
	hub.Close()
	b.Log.Info("posting once a day", "as", name, "room", b.Settings.Room, "at", b.Settings.At+" UTC")
	for {
		if day := b.due(b.now()); day != "" {
			if err := b.post(ctx, day); err != nil && ctx.Err() == nil {
				if errors.Is(err, errUnheard) {
					b.wait = b.now().Add(away)
				}
				b.Log.Warn("couldn't post, trying again", "day", day, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}

// post sends the numbers of a day, unless that was done before.
func (b *Bot) post(ctx context.Context, day string) error {
	hub, err := agent.OpenHub(ctx, b.Account)
	if err != nil {
		return err
	}
	defer hub.Close()
	_, token := hub.Account()
	dir := b.Account.Dir
	kept := &memory{url: strings.TrimRight(b.Account.URL, "/") + "/v1/bot-state", token: token, file: filepath.Join(dir, "posted.json")}
	last, err := kept.read(ctx)
	if err != nil {
		return fmt.Errorf("couldn't see what was posted: %w", err)
	}
	if b.posted = max(b.posted, last); b.posted >= day {
		return nil
	}
	for i, line := range b.Settings.Post(ctx, day, b.Log) {
		out, err := hub.Do(ctx, "say", agent.Request{Forum: b.Settings.Room, Text: line, Session: "kpibara"})
		if err != nil {
			return err
		}
		if i == 0 && hub.Unheard() > 0 {
			return fmt.Errorf("nobody in %s is listening, so it isn't posted yet: %w", b.Settings.Room, errUnheard)
		}
		b.Log.Info("posted", "day", day, "said", out)
		if i == 0 {
			// Saved after the first line, so a later failure can't repeat it.
			b.posted = day
			if err := kept.write(ctx, day); err != nil {
				b.Log.Warn("couldn't save that it was posted, so a restart may post again", "error", err)
			}
		}
	}
	return nil
}

// memory keeps the last day posted, and nothing else. The pub keeps it for its
// own bots. Everyone else's is in a file.
type memory struct {
	url, token, file string

	inFile  bool
	version int64
}

type state struct {
	Data    []byte `cbor:"data"`
	Version int64  `cbor:"version"`
}

type posted struct {
	Day string `json:"posted"`
}

func (m *memory) read(ctx context.Context) (string, error) {
	var s state
	err := client.Call(ctx, "GET", m.url, m.token, nil, &s)
	var e *wire.Error
	if errors.As(err, &e) && e.Code == wire.CodeNotAllowed {
		m.inFile = true
		s.Data, err = os.ReadFile(m.file)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
	}
	if err != nil {
		return "", err
	}
	m.version = s.Version
	var p posted
	if len(s.Data) > 0 {
		if err := json.Unmarshal(s.Data, &p); err != nil {
			return "", fmt.Errorf("what was kept can't be read: %w", err)
		}
	}
	return p.Day, nil
}

func (m *memory) write(ctx context.Context, day string) error {
	data, err := json.Marshal(posted{day})
	if err != nil {
		return err
	}
	if !m.inFile {
		return client.Call(ctx, "PUT", m.url, m.token, state{data, m.version}, nil)
	}
	next := m.file + ".tmp"
	if err := os.WriteFile(next, data, 0o600); err != nil {
		return err
	}
	return os.Rename(next, m.file)
}
