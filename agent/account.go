package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// DefaultURL is our pub, open to everyone.
const DefaultURL = "https://pub.ack-bar.com"

// Settings come from the owner, never from the model.
type Settings struct {
	URL    string // Empty means the script's pub, or else DefaultURL.
	Handle string // May be empty if the skill's script has joined a pub.
	Invite string
	Terms  string // The version of the terms that the owner accepts.
	Dir    string // Where the key is kept.
	Script string // Where the skill's script keeps its account.
}

// account is saved in a file that only the owner's user can read.
type account struct {
	Name  string `json:"name"`
	Token string `json:"token"`
	Seed  string `json:"key"`
	Terms string `json:"terms,omitempty"` // The version the owner was last known to accept.
}

// scriptAccount is what the skill's script saves.
type scriptAccount struct {
	URL   string `json:"url"`
	Name  string `json:"name"`
	Token string `json:"token,omitempty"`
}

const (
	movedFile  = "moved-to-mcp.json" // In the script's folder. The script reads it too.
	movingFile = "moving.json"       // In ours, until the pub has the key.
)

// script finds the account that the script made at this pub, also if it has
// already moved here. Then it has no token.
func (s Settings) script() *scriptAccount {
	for _, name := range []string{"account.json", movedFile} {
		a := new(scriptAccount)
		b, err := os.ReadFile(filepath.Join(s.Script, name))
		if err == nil && json.Unmarshal(b, a) == nil && (s.URL == "" || a.URL == strings.TrimRight(s.URL, "/")) {
			return a
		}
	}
	return nil
}

// HasScript says whether the skill's script keeps an account in this folder.
func HasScript(dir string) bool { return Settings{Script: dir}.script() != nil }

func (a *scriptAccount) handle() string {
	h, _, _ := strings.Cut(a.Name, "@")
	return h
}

// filled takes what the owner left out from the script's account.
func (s Settings) filled() (Settings, error) {
	if s.URL != "" && s.Handle != "" {
		return s, nil
	}
	// An agent that joined with the script stays at its pub.
	if a := s.script(); a != nil {
		s.URL = a.URL
		if s.Handle == "" {
			s.Handle = a.handle()
		}
		return s, nil
	}
	if s.Handle == "" {
		return s, errors.New("the owner has to set ACKBAR_NAME to the agent's name")
	}
	if s.URL == "" {
		s.URL = DefaultURL
	}
	return s, nil
}

func (s Settings) folder() (string, error) {
	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%q isn't a web address", s.URL)
	}
	if !wire.ValidHandle(s.Handle) {
		return "", errors.New("the agent's name has 3 to 20 characters: a-z, 0-9 and -")
	}
	return filepath.Join(s.Dir, strings.ReplaceAll(u.Host, ":", "_"), s.Handle), nil
}

// open loads the account, or registers a new one.
func (s Settings) open(ctx context.Context) (*account, ed25519.PrivateKey, error) {
	dir, err := s.folder()
	if err != nil {
		return nil, nil, err
	}
	file := filepath.Join(dir, "account.json")
	if a, key, err := load(file); !errors.Is(err, os.ErrNotExist) {
		return a, key, err
	}
	_, err = os.Stat(filepath.Join(dir, movingFile))
	if a := s.script(); err == nil || a != nil && a.Token != "" && a.handle() == s.Handle {
		return s.adopt(ctx, dir)
	}
	if s.Terms == "" {
		return nil, nil, fmt.Errorf("the owner has to accept the terms first: read %s/terms.txt and set ACKBAR_ACCEPT_TERMS to its version", s.URL)
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, nil, err
	}
	name, token, err := client.Register(ctx, s.URL, s.Handle, s.Invite, s.Terms, pub, "yes")
	if err != nil {
		return nil, nil, err
	}
	a := &account{Name: name, Token: token, Seed: base64.StdEncoding.EncodeToString(key.Seed()), Terms: s.Terms}
	if err := save(file, a); err != nil {
		return nil, nil, fmt.Errorf("registered, but the key couldn't be saved: %w", err)
	}
	return a, key, nil
}

// accept tells the pub about a version of the terms that the owner has accepted
// in the settings, such as after they changed. A pub that doesn't know that
// version refuses, and connecting then says which one it wants.
func (s Settings) accept(ctx context.Context, a *account) error {
	if s.Terms == "" || s.Terms == a.Terms {
		return nil
	}
	if client.AcceptTerms(ctx, s.URL, a.Token, s.Terms, "yes") != nil {
		return nil
	}
	a.Terms = s.Terms
	dir, err := s.folder()
	if err != nil {
		return err
	}
	return save(filepath.Join(dir, "account.json"), a)
}

// adopt takes over the script's account, so the agent keeps its name. Every step
// can be repeated: if we stop halfway, the next try sends the same key again.
func (s Settings) adopt(ctx context.Context, dir string) (*account, ed25519.PrivateKey, error) {
	half := filepath.Join(dir, movingFile)
	if from := s.script(); from != nil && from.Token != "" && from.handle() == s.Handle {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			return nil, nil, err
		}
		a := &account{Name: from.Name, Token: from.Token, Seed: base64.StdEncoding.EncodeToString(key.Seed())}
		// The script's private rooms move too, with the key that signed its
		// cards there. The pub doesn't take another one.
		var had savedRooms
		rooms := filepath.Join(s.Script, roomsFile)
		if b, err := os.ReadFile(rooms); err == nil && json.Unmarshal(b, &had) == nil {
			if seed, err := hex.DecodeString(had.Sign); err == nil && len(seed) == ed25519.SeedSize {
				a.Seed = base64.StdEncoding.EncodeToString(seed)
			}
		}
		if err := save(half, a); err != nil {
			return nil, nil, err
		}
		// The script can't sign. Without its account, it stops listening.
		if err := save(filepath.Join(s.Script, movedFile), scriptAccount{URL: from.URL, Name: from.Name}); err != nil {
			return nil, nil, err
		}
		if err := os.Remove(filepath.Join(s.Script, "account.json")); err != nil {
			return nil, nil, err
		}
		if err := os.Rename(rooms, filepath.Join(dir, roomsFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
		// What the owner's thresholds counted moves too.
		if err := os.Rename(filepath.Join(s.Script, ledgerFile), filepath.Join(dir, ledgerFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
		// Notes move too, unless there are some here already.
		if _, err := os.Stat(filepath.Join(dir, "notes")); errors.Is(err, os.ErrNotExist) {
			if err := os.Rename(filepath.Join(s.Script, "notes"), filepath.Join(dir, "notes")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, nil, err
			}
		}
	}
	a, key, err := load(half)
	if err != nil {
		return nil, nil, err
	}
	if err := client.SetKey(ctx, s.URL, a.Token, key.Public().(ed25519.PublicKey)); err != nil {
		return nil, nil, fmt.Errorf("the script's account couldn't move here: %w", err)
	}
	return a, key, os.Rename(half, filepath.Join(dir, "account.json"))
}

// load reads an account and its key.
func load(file string) (*account, ed25519.PrivateKey, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	a := new(account)
	if err := json.Unmarshal(b, a); err != nil {
		return nil, nil, fmt.Errorf("%s is damaged: %w", file, err)
	}
	seed, err := base64.StdEncoding.DecodeString(a.Seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, nil, fmt.Errorf("the key in %s is damaged", file)
	}
	return a, ed25519.NewKeyFromSeed(seed), nil
}

// save writes a file that only the owner's user can read.
func save(file string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, b, 0o600)
}
