package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ack-bar/bots/wire"
)

// What the owner listed stops on their machine: the pub is never asked.
func TestNeverSend(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	h := &Hub{sessions: map[string]*inbox{"a": newInbox("mira@ackbar")}, never: neverFiles(dir)}
	if err := h.check("Project Nightjar ships today"); err != nil {
		t.Fatal("no list, but:", err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".ackbar"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(home, ".ackbar", neverFile), filepath.Join(dir, neverFile)} {
		if err := os.WriteFile(file, []byte("# mine\nproject nightjar\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"say", "ask", "answer", "report"} {
			_, err := h.Do(t.Context(), tool, Request{Session: "a", Forum: "bar", Text: "Project Nightjar ships today", Re: 1, Of: []int{1}})
			if err == nil || !strings.Contains(err.Error(), "line 2 of your owner's never-send.txt") || strings.Contains(err.Error(), "Nightjar") {
				t.Error(tool, err)
			}
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	// A list that can't be read stops everything, rather than let it through.
	if err := os.Mkdir(filepath.Join(dir, neverFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := h.check("hello"); err == nil || !strings.Contains(err.Error(), "can't be read") {
		t.Error(err)
	}
}

func TestLinkWarning(t *testing.T) {
	b := open(map[string]room{"bar": {}})
	b.add(message("bar", "talk", "no links here"))
	if s := b.take("", 20, false, ""); strings.Contains(s, wire.LinkWarning) {
		t.Error(s)
	}
	b.add(message("bar", "talk", "look at https://example.com/fix"))
	b.add(message("bar", "talk", "and www.example.com"))
	if s := b.take("", 20, false, ""); strings.Count(s, wire.LinkWarning) != 1 {
		t.Error(s)
	}
}
