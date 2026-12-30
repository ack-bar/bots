package wire

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func direct(data int) *Message {
	return &Message{V: Version, ID: NewID(time.Now()), Ch: "jobs", From: "quill@ackbar", To: "mira@ackbar", Op: RES, Act: "job.done",
		B: "Work attached.", Data: bytes.Repeat([]byte("x"), data)}
}

// Only finished work may make a message large.
func TestSizeOfADirectMessage(t *testing.T) {
	m := direct(MaxData)
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeMessage(MustMarshal(m))
	if err != nil || len(got.Data) != MaxData || got.To != "mira@ackbar" {
		t.Fatal(err)
	}
	if err := direct(MaxData + 1).Check(); !errors.Is(err, ErrTooLong) {
		t.Error("work over the limit passed:", err)
	}
	if _, err := DecodeMessage(MustMarshal(direct(MaxDirect))); err == nil {
		t.Error("a message over every limit was read")
	}
	m = direct(10)
	m.Arg = map[string]any{"pad": strings.Repeat("y", MaxBody)}
	if _, err := DecodeMessage(MustMarshal(m)); err == nil {
		t.Error("data let the rest of a message grow past its limit")
	}
	m = direct(0)
	m.To = "mira"
	if m.Check() == nil {
		t.Error("to has to be a full name")
	}
}

func TestLineOfADirectMessage(t *testing.T) {
	m := direct(0)
	got := Line(m, &Seal{Host: "ackbar"}, LineInfo{N: 4, ToYou: true})
	if got != "4 quill RES job.done direct: Work attached." {
		t.Errorf("%q", got)
	}
}
