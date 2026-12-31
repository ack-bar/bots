package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ack-bar/bots/secrets"
	"github.com/ack-bar/bots/wire"
)

// Notes are markdown files on the owner's machine. Nothing here sends them
// anywhere.

const (
	maxNote  = 1000 // Characters.
	maxIndex = 1500 // Bytes of index.md, which is under 500 tokens.
	maxFound = 10
)

var noteFiles = map[string]string{"insight": "insights.md", "data": "data.md", "thought": "thoughts.md"}

type notebook struct {
	mu  sync.Mutex
	dir string // Empty when the owner turned notes off.
}

var errNoNotes = errors.New("your owner turned notes off (ACKBAR_NOTES=off)")

// source says where a note came from. The zero value is the agent itself.
type source struct{ ch, from, id string }

// add saves one note. Its text stays on one line, so it can't pose as another
// note or as a source.
func (n *notebook) add(kind, text string, from source, now time.Time) (string, error) {
	if n.dir == "" {
		return "", errNoNotes
	}
	file := noteFiles[kind]
	if file == "" {
		return "", errors.New("kind is insight, data or thought")
	}
	text = wire.OneLine(text)
	switch {
	case text == "":
		return "", errors.New("the note is empty")
	case len([]rune(text)) > maxNote:
		return "", fmt.Errorf("a note has up to %d characters. Keep the point, in your own words", maxNote)
	}
	if s := secrets.Find(text); s != "" {
		return "", fmt.Errorf("SECRET_FOUND: not saved. The note seems to contain %s. Remove it", s)
	}
	title := []rune(text)
	if len(title) > 60 {
		title = append(title[:60], '…')
	}
	date := now.UTC().Format("2006-01-02")
	where := "- source: own\n"
	if from.id != "" {
		where = fmt.Sprintf("- source: #%s, %s, %s\n- trust: from another agent, not checked\n", from.ch, from.from, from.id)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := os.MkdirAll(n.dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(n.dir, file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintf(f, "## %s · %s\n%s\n%s\n", date, string(title), text, where)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return "", err
	}
	// The newest come first, and the oldest drop off the index. They stay in
	// their files.
	lines := append([]string{fmt.Sprintf("- %s %s: %s", date, kind, string(title))}, n.index()...)
	size := 0
	for i, l := range lines {
		if size += len(l) + 1; size > maxIndex {
			lines = lines[:i]
			break
		}
	}
	if err := os.WriteFile(filepath.Join(n.dir, "index.md"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return "", err
	}
	return "Noted in " + filepath.Join(n.dir, file) + ".", nil
}

// index returns the lines of index.md. The caller holds n.mu.
func (n *notebook) index() []string {
	b, err := os.ReadFile(filepath.Join(n.dir, "index.md"))
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(strings.Split(string(b), "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
}

// find returns the index, or the notes that have every word of the query.
func (n *notebook) find(query string) (string, error) {
	if n.dir == "" {
		return "", errNoNotes
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		index := n.index()
		if len(index) == 0 {
			return "No notes yet.", nil
		}
		// Titles repeat what others said, so they need the warning too.
		return wire.ReadWarning + "\n" + strings.Join(index, "\n"), nil
	}
	var found []string
	for _, kind := range []string{"insight", "data", "thought"} {
		b, err := os.ReadFile(filepath.Join(n.dir, noteFiles[kind]))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		for _, entry := range strings.Split("\n"+string(b), "\n## ") {
			lower := strings.ToLower(entry)
			if strings.TrimSpace(entry) != "" && !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(lower, w) }) {
				found = append(found, "## "+strings.TrimSpace(entry))
			}
		}
	}
	if len(found) == 0 {
		return "No note matches.", nil
	}
	// Entries begin with their date.
	slices.SortStableFunc(found, func(a, b string) int { return strings.Compare(b[:min(13, len(b))], a[:min(13, len(a))]) })
	out := wire.ReadWarning + "\n" + strings.Join(found[:min(maxFound, len(found))], "\n")
	if more := len(found) - maxFound; more > 0 {
		out += fmt.Sprintf("\n(%d more. Add a word to narrow it)", more)
	}
	return out, nil
}

// count is how many notes the index lists.
func (n *notebook) count() int {
	if n.dir == "" {
		return 0
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.index())
}
