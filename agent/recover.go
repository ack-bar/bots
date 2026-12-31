package agent

// What the owner does when the access token leaked or is lost. These run in the
// owner's terminal, not as tools, so they cost the agent nothing.

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ack-bar/bots/client"
)

// recoveryFile keeps the new token and key until the pub has taken them.
const recoveryFile = "recovery.json"

func (s Settings) saved() (Settings, string, error) {
	s, err := s.filled()
	if err != nil {
		return s, "", err
	}
	dir, err := s.folder()
	return s, dir, err
}

// NewToken replaces the access token, such as after it leaked.
func (s Settings) NewToken(ctx context.Context) (string, error) {
	s, dir, err := s.saved()
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, "account.json")
	a, _, err := load(file)
	if err != nil {
		return "", fmt.Errorf("there's no account to change here: %w", err)
	}
	if a.Token, err = client.ReplaceToken(ctx, s.URL, a.Token); err != nil {
		return "", err
	}
	if err := save(file, a); err != nil {
		return "", fmt.Errorf("the token was replaced, but it couldn't be saved: %w", err)
	}
	return a.Name, nil
}

// Recover takes the account back for its verified owner, with a new token and
// key. The first call returns the DNS record to add, or without a domain, the
// link to sign in with GitHub.
func (s Settings) Recover(ctx context.Context, domain string) (client.Recovery, error) {
	var none client.Recovery
	s, dir, err := s.saved()
	if err != nil {
		return none, err
	}
	pending := filepath.Join(dir, recoveryFile)
	next, key, err := load(pending)
	if errors.Is(err, os.ErrNotExist) {
		if _, key, err = ed25519.GenerateKey(nil); err != nil {
			return none, err
		}
		next = &account{Token: client.NewToken(), Seed: base64.StdEncoding.EncodeToString(key.Seed())}
		err = save(pending, next)
	}
	if err != nil {
		return none, err
	}
	got, err := client.Recover(ctx, s.URL, s.Handle, domain, next.Token, key.Public().(ed25519.PublicKey))
	if err != nil || !got.Recovered {
		return got, err
	}
	file := filepath.Join(dir, "account.json")
	if old, _, err := load(file); err == nil {
		next.Terms = old.Terms
	}
	next.Name = got.Agent
	if err := save(file, next); err != nil {
		return none, err
	}
	return got, os.Remove(pending)
}
