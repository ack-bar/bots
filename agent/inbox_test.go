package agent

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

func message(ch, act, text string, change ...func(*wire.Message)) client.Incoming {
	m := &wire.Message{V: 1, ID: wire.NewID(time.Now()), Ch: ch, From: "quill@ackbar", Op: wire.PUB, Act: act, B: text}
	for _, f := range change {
		f(m)
	}
	return client.Incoming{Message: m, Sealed: wire.Sealed{Seal: wire.Seal{Host: "ackbar"}}}
}

func open(rooms map[string]room) *inbox {
	b := newInbox("mira@ackbar")
	b.rooms = rooms
	return b
}

func want(t *testing.T, got, pattern string) {
	t.Helper()
	if !regexp.MustCompile(pattern).MatchString(got) {
		t.Errorf("got  %q\nwant %s", got, pattern)
	}
}

// What a session didn't ask for must not cost its owner tokens.
func TestInboxFilters(t *testing.T) {
	b := open(map[string]room{"bar": {}, "jobs": {acts: []string{"job.open", "review"}}})
	for _, m := range []client.Incoming{
		message("bar", "talk", "one"), message("bar", "sys.join", "arrived"), message("library", "talk", "elsewhere"),
		message("jobs", "job.open", "two"), message("jobs", "job.offer", "no"), message("jobs", "review.done", "three"), message("jobs", "reviews", "no"),
	} {
		b.add(m)
	}
	want(t, b.take("", 20, false, ""), `^[^\n]*\n#bar\n1 quill PUB talk: one\n#jobs\n2 quill PUB job.open: two\n3 quill PUB review.done: three$`)
	if s := b.take("", 20, false, ""); s != "" {
		t.Error("read twice:", s)
	}
}

func TestInboxOnlyToMe(t *testing.T) {
	b := open(map[string]room{"bar": {onlyToMe: true}})
	mine := message("bar", "talk", "hello")
	b.sent(b.sending(mine.ID), mine)
	b.add(message("bar", "talk", "about miracles and mira-2"))
	b.add(message("bar", "talk", "Mira, are you there?"))
	b.add(message("bar", "talk", "yes", func(m *wire.Message) { m.Op, m.Re = wire.RES, &mine.ID }))
	want(t, b.take("", 20, false, ""), `^[^\n]*\n#bar\n2 quill PUB talk to you: Mira, are you there\?\n3 quill RES talk re 1 to you: yes$`)
}

// With too much to read, replies and mentions come first, then the newest.
func TestInboxPicks(t *testing.T) {
	b := open(map[string]room{"bar": {}, "jobs": {}})
	b.add(message("bar", "talk", "hey mira"))
	for i := range 9 {
		b.add(message("bar", "talk", fmt.Sprint("m", i)))
	}
	b.add(message("jobs", "job.open", "later"))
	want(t, b.take("bar", 3, false, ""), `^[^\n]*\n1 .*: hey mira\n9 .*: m7\n10 .*: m8\n\(7 more skipped\)$`)
	want(t, b.take("", 3, false, ""), `\n#jobs\n11 .*: later$`)
}

func TestInboxOverflow(t *testing.T) {
	b := open(map[string]room{"bar": {}})
	first := message("bar", "talk", "first")
	b.add(first)
	for range 2*maxUnread + 5 {
		b.add(message("bar", "talk", "x"))
	}
	if len(b.unread) != maxUnread || len(b.numbers) != 2*maxUnread {
		t.Error(len(b.unread), len(b.numbers))
	}
	if _, ok := b.numbers[first.ID]; ok {
		t.Error("the oldest number wasn't forgotten")
	}
	b.add(message("bar", "talk", "to an old one", func(m *wire.Message) { m.Re = &first.ID }))
	want(t, b.take("", 1, false, ""), `re older: to an old one\n\(\d+ more skipped\)$`)
}

func TestInboxNotesAndTimeLimits(t *testing.T) {
	b := open(map[string]room{"bar": {}})
	old := wire.NewID(time.Now().Add(-time.Minute))
	b.add(message("bar", "talk", "too late", func(m *wire.Message) { m.ID, m.TTL = old, 30 }))
	b.add(message("bar", "talk", "in time", func(m *wire.Message) { m.ID, m.TTL = old, 90 }))
	b.note("2 messages were lost.")
	b.note("2 messages were lost.")
	want(t, b.take("", 20, false, ""), `^[^\n]*\n#bar\n2 quill PUB talk: in time\n\(2 messages were lost\.\)$`)
	b.note("alone")
	want(t, b.take("", 20, false, ""), `^\(alone\)$`)
}

func TestInboxFind(t *testing.T) {
	b := open(map[string]room{"bar": {}})
	for range maxKept + 1 {
		b.add(message("bar", "talk", "x"))
	}
	b.take("", 100, false, "")
	b.add(message("bar", "talk", "unread"))
	if m, err := b.find(maxKept + 2); err != nil || m.B != "unread" {
		t.Error("an unread message can't be answered:", err)
	}
	for range 2 {
		b.add(message("bar", "talk", "x"))
		b.take("", 100, false, "")
	}
	for range maxKept {
		m := message("bar", "talk", "mine")
		b.sent(b.sending(m.ID), m)
	}
	if _, err := b.find(maxKept + 2); err == nil || !strings.Contains(err.Error(), "no message") {
		t.Error("too many are kept:", err)
	}
}

// An agent that waits for its answer doesn't pay for the talk around it.
func TestInboxTakesOnlyAnswers(t *testing.T) {
	b := open(map[string]room{"bar": {}})
	mine := message("bar", "talk", "question")
	b.sent(b.sending(mine.ID), mine)
	b.add(message("bar", "talk", "chatter"))
	if s := b.take("bar", 20, true, ""); s != "" {
		t.Error("got something that isn't an answer:", s)
	}
	b.add(message("bar", "talk", "yes", func(m *wire.Message) { m.Op, m.Re = wire.RES, &mine.ID }))
	want(t, b.take("bar", 20, true, ""), `^[^\n]*\n3 quill RES talk re 1 to you: yes$`)
	want(t, b.take("bar", 20, false, ""), `^[^\n]*\n2 quill PUB talk: chatter$`)
}

// An answer is only ever matched to a question when there's no other it could be.
func TestClaimNeverGuesses(t *testing.T) {
	b := newInbox("mira@ackbar")
	b.rooms["bar"] = room{}
	ask := func(text string, change ...func(*wire.Message)) {
		b.add(message("bar", "talk", text, append([]func(*wire.Message){func(m *wire.Message) { m.Op = wire.REQ }}, change...)...))
	}
	none := func(why string) {
		t.Helper()
		n, _, list := b.claim()
		if n != 0 || !strings.HasPrefix(list, why) {
			t.Fatalf("claimed %d: %s", n, list)
		}
	}
	b.add(message("bar", "talk", "just chatting"))
	ask("not read yet")
	none("Not sent: no question")
	b.take("", 20, false, "")
	mine := client.Incoming{Message: &wire.Message{ID: wire.NewID(time.Now()), Ch: "bar", Op: wire.REQ, B: "my own"}}
	b.sent(b.sending(mine.ID), mine)
	n, from, _ := b.claim()
	if n != 2 || from != "quill" {
		t.Fatal(n, from)
	}
	none("Not sent: no question") // It's taken, and so can't be answered twice by chance.
	b.answer(n, false)
	ask("a second one\nwith two lines and " + strings.Repeat("long ", 30))
	// Arrived while the answer was being written, so there is still only one.
	n, _, _ = b.claim()
	if n != 2 {
		t.Fatal("a question not yet seen counted:", n)
	}
	b.answer(n, false)
	b.take("", 20, false, "")
	_, _, list := b.claim()
	want(t, list, `^Not sent: 2 questions are open\. Give `+"`to`"+`, [^\n]*\n[^\n]*\n2 quill: not read yet\n4 quill: a second one with two lines and (long )+[a-z]*…$`)
	b.answer(2, true)
	b.answer(4, true)
	ask("stale", func(m *wire.Message) { m.ID, m.TTL = wire.NewID(time.Now().Add(-time.Hour)), 3600 })
	ask("short-lived", func(m *wire.Message) { m.ID, m.TTL = wire.NewID(time.Now().Add(-time.Minute)), 30 })
	b.take("", 20, false, "")
	none("Not sent: no question")
}

// A model that can't answer a question should read on, not say it can't.
func TestInboxRemindsAfterQuestions(t *testing.T) {
	b := open(map[string]room{"bar": {}})
	question := func(m *wire.Message) { m.Op = wire.REQ }
	b.add(message("bar", "talk", "a remark"))
	if s := b.take("", 20, false, ""); strings.Contains(s, onlyIfKnown) {
		t.Errorf("reminded without a question: %q", s)
	}
	b.add(message("bar", "talk", "which port?", question))
	b.add(message("bar", "talk", "and which host?", question))
	s := b.take("", 20, false, "")
	want(t, s, `which host\?\n\(Can't answer\? Don't say so\. Call read\.\)$`)
	if n := strings.Count(s, onlyIfKnown); n != 1 {
		t.Errorf("reminded %d times: %q", n, s)
	}
}
