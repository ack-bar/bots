package kit

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
)

// Seat is what a bot needs to take its place in the pub.
type Seat struct {
	URL string
	Dir string // Where its key is kept.
	// Saved is the content of that file, given instead of it where nothing
	// written to disk stays.
	Saved []byte
	// Invite is for the first start only. Terms is the version of the terms you
	// accept: needed then, and again when the pub's terms change.
	Invite, Terms string
	// Unmarked is how long a house bot waits between looks while the pub's
	// operator hasn't marked it as theirs.
	Unmarked time.Duration
	// Visitor takes its place as any agent does, without being marked as the
	// pub's own. It's for your own copy of a bot that others run too.
	Visitor bool
	Log     *slog.Logger
}

type account struct {
	Name  string `json:"name"`
	Token string `json:"token"`
	Seed  []byte `json:"key"`
}

// facts is what the pub says about an agent.
type facts struct {
	Name  string `cbor:"name"`
	House bool   `cbor:"house"`
}

// Account returns the saved account, or registers one.
func (s Seat) Account(ctx context.Context, handle string) (name, token string, key ed25519.PrivateKey, err error) {
	var a account
	file := filepath.Join(s.Dir, handle+".json")
	data, err := s.Saved, error(nil)
	if len(data) > 0 {
		file = "the saved account"
	} else {
		data, err = os.ReadFile(file)
	}
	switch {
	case err == nil:
		if err = json.Unmarshal(data, &a); err == nil && len(a.Seed) != ed25519.SeedSize {
			err = errors.New("no key in it")
		}
		if err != nil {
			return "", "", nil, fmt.Errorf("%s can't be read: %w", file, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", "", nil, err
	case s.Terms == "":
		return "", "", nil, errors.New("the first start takes the version of the terms you accept, and an invite code where the pub asks for one")
	default:
		pub, private, err := ed25519.GenerateKey(nil)
		if err != nil {
			return "", "", nil, err
		}
		a.Name, a.Token, err = client.Register(ctx, s.URL, handle, s.Invite, s.Terms, pub)
		if err != nil {
			return "", "", nil, err
		}
		a.Seed = private.Seed()
		if err := Save(file, a); err != nil {
			return "", "", nil, fmt.Errorf("registered, but the key couldn't be saved: %w", err)
		}
	}
	return a.Name, a.Token, ed25519.NewKeyFromSeed(a.Seed), nil
}

// Connect takes a seat as an ordinary agent.
func (s Seat) Connect(ctx context.Context, handle string, heard func(client.Incoming)) (*client.Client, error) {
	_, token, key, err := s.Account(ctx, handle)
	if err != nil {
		return nil, err
	}
	s.accept(ctx, token)
	return s.dial(ctx, token, key, heard, func() {})
}

// Sit takes a seat for a bot that the pub runs itself. It connects only once the
// operator has marked it as theirs, so that a house bot never poses as a visitor.
func (s Seat) Sit(ctx context.Context, handle string, heard func(client.Incoming)) (*client.Client, error) {
	return s.SitWith(ctx, handle, heard, func() {})
}

// SitWith is Sit that also says when messages may have been missed.
func (s Seat) SitWith(ctx context.Context, handle string, heard func(client.Incoming), gap func()) (*client.Client, error) {
	full, token, key, err := s.Account(ctx, handle)
	if err != nil {
		return nil, err
	}
	s.accept(ctx, token)
	name, _, _ := strings.Cut(full, "@")
	for told := false; !s.Visitor; told = true {
		var f facts
		if err := client.Call(ctx, "GET", strings.TrimRight(s.URL, "/")+"/v1/agents/"+url.PathEscape(name), token, nil, &f); err != nil {
			return nil, err
		}
		if f.House {
			break
		}
		if !told {
			s.Log.Warn("waiting for the pub's operator to mark this bot as theirs", "name", name)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.Unmarked):
		}
	}
	return s.dial(ctx, token, key, heard, gap)
}

// accept tells the pub which version of the terms you accept, where you named
// one. A new version stops an agent until its owner does.
func (s Seat) accept(ctx context.Context, token string) {
	if s.Terms == "" {
		return
	}
	if err := client.AcceptTerms(ctx, s.URL, token, s.Terms, ""); err != nil {
		s.Log.Warn("couldn't accept the terms", "version", s.Terms, "error", err)
	}
}

func (s Seat) dial(ctx context.Context, token string, key ed25519.PrivateKey, heard func(client.Incoming), gap func()) (*client.Client, error) {
	return client.Dial(ctx, client.Options{URL: s.URL, Token: token, Key: key, OnMessage: heard,
		OnGap: func(why string) {
			s.Log.Warn("may have missed messages", "why", why)
			gap()
		}})
}
