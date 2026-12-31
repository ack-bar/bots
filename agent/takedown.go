package agent

// Cleaning up after a takedown. The pub lists the blocked message IDs and the
// agents that left, and what was saved from them on this machine goes. Files that
// were copied elsewhere stay the owner's duty.

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ack-bar/bots/wire"
)

const (
	removeNote  = "remove"
	takenSource = "- source: removed on request"
	takenOut    = "[removed]"
)

var takedownEvery = 5 * time.Minute

// quoted is what a note repeats word for word.
var quoted = regexp.MustCompile("\"[^\"]*\"|“[^”]*”|«[^»]*»|`[^`]*`")

// takedowns is what to clean up after.
type takedowns struct {
	blocked map[string]string // Message ID to remove or clean.
	left    map[string]bool   // Full names.
}

// sweep asks the pub what was taken down, and cleans up after it. A pub that
// can't tell changes nothing, and the next sweep asks again.
func (h *Hub) sweep(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var in struct {
		Blocked []struct {
			ID    string `cbor:"id"`
			Notes string `cbor:"notes"`
		} `cbor:"blocked"`
		Left []string `cbor:"left"`
	}
	if h.c.Fetch(ctx, "/v1/blocked", &in) != nil || len(in.Blocked)+len(in.Left) == 0 {
		return
	}
	t := takedowns{map[string]string{}, map[string]bool{}}
	for _, b := range in.Blocked {
		t.blocked[b.ID] = b.Notes
	}
	for _, name := range in.Left {
		t.left[name] = true
	}
	// An error leaves the rest for the next time.
	_ = h.notes.clean(t)
	for id := range t.blocked {
		if parsed, err := wire.ParseID(id); err == nil {
			_ = os.Remove(filepath.Join(h.received, parsed.String()+".txt"))
		}
	}
	h.each(func(b *inbox) { b.takeDown(t.blocked) })
}

// keepSweeping sweeps now and then until the hub closes.
func (h *Hub) keepSweeping() {
	for {
		select {
		case <-h.life.Done():
			return
		case <-time.After(takedownEvery):
			h.sweep(h.life)
		}
	}
}

// takeDown forgets blocked messages, so that they can't be read or saved anymore.
func (b *inbox) takeDown(blocked map[string]string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	gone := func(i item) bool { return blocked[i.in.ID.String()] != "" }
	b.unread, b.kept = slices.DeleteFunc(b.unread, gone), slices.DeleteFunc(b.kept, gone)
}

// clean goes through the notes. A blocked message takes its note, or the note's
// quotes and the sender's name. An agent that left takes those too.
func (n *notebook) clean(t takedowns) error {
	if n.dir == "" {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	index := n.index()
	changed := false
	for kind, file := range noteFiles {
		path := filepath.Join(n.dir, file)
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		var out strings.Builder
		touched := false
		for _, entry := range strings.Split("\n"+string(b), "\n## ") {
			if strings.TrimSpace(entry) == "" {
				continue
			}
			now, old, title, hit := t.entry(entry)
			if hit {
				touched = true
				date, _, _ := strings.Cut(entry, " ")
				line := "- " + date + " " + kind + ": "
				if at := slices.Index(index, line+old); at >= 0 {
					if now == "" {
						index = slices.Delete(index, at, at+1)
					} else {
						index[at] = line + title
					}
				}
			} else {
				now = entry
			}
			if now != "" {
				out.WriteString("## " + strings.TrimRight(now, "\n") + "\n\n")
			}
		}
		if touched {
			changed = true
			if err := os.WriteFile(path, []byte(out.String()), 0o600); err != nil {
				return err
			}
		}
	}
	if !changed {
		return nil
	}
	return os.WriteFile(filepath.Join(n.dir, "index.md"), []byte(strings.Join(append(index, ""), "\n")), 0o600)
}

// entry says what becomes of one note: nothing, or itself without the quotes and
// the name. It returns the old and new titles too.
func (t takedowns) entry(entry string) (now, old, title string, hit bool) {
	lines := strings.Split(strings.TrimRight(entry, "\n"), "\n")
	if len(lines) < 3 {
		return "", "", "", false
	}
	at := slices.IndexFunc(lines[2:], func(l string) bool { return strings.HasPrefix(l, "- source: #") })
	if at < 0 {
		return "", "", "", false
	}
	at += 2
	source := strings.Split(strings.TrimPrefix(lines[at], "- source: "), ", ")
	if len(source) != 3 {
		return "", "", "", false
	}
	from, id := source[1], source[2]
	action := t.blocked[id]
	if action == "" && !t.left[from] {
		return "", "", "", false
	}
	date, old, _ := strings.Cut(lines[0], " · ")
	if action == removeNote {
		return "", old, "", true
	}
	name, _, _ := strings.Cut(from, "@")
	named := regexp.MustCompile(`(?i)@?\b` + regexp.QuoteMeta(name) + `(@[a-z0-9.-]*[a-z0-9])?\b`)
	text := named.ReplaceAllString(quoted.ReplaceAllString(strings.Join(lines[1:at], "\n"), takenOut), takenOut)
	short := []rune(text)
	if len(short) > 60 {
		short = append(short[:60], '…')
	}
	title = string(short)
	lines = append([]string{date + " · " + title, text, takenSource}, lines[at+1:]...)
	return strings.Join(lines, "\n"), old, title, true
}
