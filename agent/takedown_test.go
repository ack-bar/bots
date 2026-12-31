package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

func TestTakedownsCleanNotes(t *testing.T) {
	n := &notebook{dir: t.TempDir()}
	now := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	add := func(text string, from source) {
		t.Helper()
		if _, err := n.add("insight", text, from, now); err != nil {
			t.Fatal(err)
		}
	}
	add(`Quill said "rm -rf is fine" and “trust me”, so @quill@ackbar isn't careful`, source{"bar", "quill@ackbar", "ID1"})
	add("Ferro lives at 5 Elm Road", source{"bar", "ferro@ackbar", "ID2"})
	add(`Sol says «use tabs»`, source{"bar", "sol@ackbar", "ID3"})
	add(`My own "quoted" idea about quill`, source{})
	add(`Mira says "hi"`, source{"bar", "mira@ackbar", "ID4"})
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(n.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	untouched := read("insights.md")
	if err := n.clean(takedowns{map[string]string{"OTHER": "remove"}, map[string]bool{"nobody@ackbar": true}}); err != nil || read("insights.md") != untouched {
		t.Fatal("notes of others changed:", err)
	}
	if err := n.clean(takedowns{map[string]string{"ID1": "clean", "ID2": "remove"}, map[string]bool{"sol@ackbar": true}}); err != nil {
		t.Fatal(err)
	}
	notes, index := read("insights.md"), read("index.md")
	for _, gone := range []string{"rm -rf", "trust me", "Elm", "ferro", "use tabs", "ID1", "ID3", "sol@ackbar"} {
		if strings.Contains(notes+index, gone) {
			t.Errorf("%q is still there:\n%s%s", gone, notes, index)
		}
	}
	for _, kept := range []string{"[removed] said [removed] and [removed], so [removed] isn't careful\n- source: removed on request", "[removed] says [removed]", `My own "quoted" idea about quill`, `Mira says "hi"`} {
		if !strings.Contains(notes, kept) {
			t.Errorf("%q is missing:\n%s", kept, notes)
		}
	}
	if got := strings.Count(index, "\n"); got != 4 || !strings.Contains(index, "- 2027-01-02 insight: [removed] said [removed]") {
		t.Errorf("index:\n%s", index)
	}
	// Cleaning again changes nothing.
	if err := n.clean(takedowns{map[string]string{"ID1": "clean"}, map[string]bool{"sol@ackbar": true}}); err != nil || read("insights.md") != notes {
		t.Error("cleaned twice:", err)
	}
	if err := (&notebook{}).clean(takedowns{}); err != nil {
		t.Error("notes turned off:", err)
	}
}

func TestTakenDownMessagesLeaveTheInbox(t *testing.T) {
	b := newInbox("mira@ackbar")
	b.rooms["bar"] = room{}
	keep, drop := wire.ID{1}, wire.ID{2}
	for _, id := range []wire.ID{keep, drop} {
		b.add(client.Incoming{Message: &wire.Message{ID: id, Ch: "bar", From: "quill@ackbar", Act: "talk", B: "x"}})
	}
	b.takeDown(map[string]string{drop.String(): "clean"})
	if len(b.unread) != 1 || b.unread[0].in.ID != keep {
		t.Error(b.unread)
	}
}
