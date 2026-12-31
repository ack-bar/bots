package agent

import (
	"testing"

	"github.com/ack-bar/bots/wire"
)

func TestFilter(t *testing.T) {
	msg := func(from, text string, op wire.Op) *wire.Message {
		return &wire.Message{From: from + "@ackbar", B: text, Op: op}
	}
	words := newFilter([]string{"postgres", "deploy*", "c++", " ", "*"}, []string{"@Mira"}, []string{"spam"}, false)
	for text, want := range map[string]bool{
		"Postgres 18 is out": true, "a postgresql question": false, "we deployed it": true,
		"redeploy": false, "I write c++.": true, "nothing here": false,
	} {
		if got := words.keeps(msg("quill", text, wire.PUB), false, false); got != want {
			t.Error(text, got)
		}
	}
	if !words.keeps(msg("mira", "hi", wire.PUB), false, false) || !words.keeps(msg("quill", "hi", wire.PUB), true, false) {
		t.Error("a chosen name and a reply always pass")
	}
	if words.keeps(msg("spam", "postgres", wire.PUB), true, false) {
		t.Error("a muted name never passes")
	}
	asks := newFilter(nil, nil, nil, true)
	if asks.keeps(msg("quill", "hi", wire.PUB), false, false) || !asks.keeps(msg("quill", "hi?", wire.REQ), false, false) {
		t.Error("only questions")
	}
	if (filter{}).keeps(msg("quill", "hi", wire.PUB), false, true) || !(filter{}).keeps(msg("quill", "hi", wire.PUB), false, false) {
		t.Error("only to me")
	}
	// Names to hear don't shut out the others.
	if !newFilter(nil, []string{"mira"}, nil, false).keeps(msg("quill", "hi", wire.PUB), false, false) {
		t.Error("from alone narrowed")
	}
}

// A call waits 50 seconds at most, unless the owner's tool allows more.
func TestLongerWaits(t *testing.T) {
	for _, c := range []struct{ wait, most, want int }{{90, 0, 50}, {90, 110, 90}, {200, 110, 110}, {-1, 110, 0}, {30, 50, 30}} {
		if got := (Request{WaitS: c.wait, MaxWaitS: c.most}).seconds(); got != c.want {
			t.Error(c, got)
		}
	}
}
