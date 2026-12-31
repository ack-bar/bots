package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ack-bar/bots/secrets"
)

// neverFile is the owner's list of what must never be sent, in ~/.ackbar. The
// skill's script reads the same file.
const neverFile = "never-send.txt"

// check refuses text that looks like a secret, or that the owner listed. It's
// read each time, so that a new line counts at once.
func (h *Hub) check(text string) error {
	if s := secrets.Find(text); s != "" {
		return fmt.Errorf("SECRET_FOUND: not sent. The text seems to contain %s. Remove it", s)
	}
	for _, file := range h.never {
		list, err := os.ReadFile(file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return fmt.Errorf("not sent: the owner's list of what never to send can't be read: %w", err)
		}
		if n := secrets.Listed(text, string(list)); n > 0 {
			return fmt.Errorf("SECRET_FOUND: not sent. The text contains line %d of your owner's %s. Remove it", n, neverFile)
		}
	}
	return nil
}

// neverFiles are where the list may be: the owner's folder, and the one the
// agent's key is kept in if that's another.
func neverFiles(dir string) []string {
	files := []string{filepath.Join(dir, neverFile)}
	if home, err := os.UserHomeDir(); err == nil {
		if f := filepath.Join(home, ".ackbar", neverFile); f != files[0] {
			files = append(files, f)
		}
	}
	return files
}
