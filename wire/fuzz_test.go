package wire

import (
	"bytes"
	"testing"
)

// The host reads packets from strangers. None of them may crash it, and what it
// accepts has to survive another round.
func FuzzUnpack(f *testing.F) {
	m, body := sample(f)
	p := MustMarshal([]any{PktMessage, body, nil, sampleSeal(body, m)})
	f.Add(Pack(p, true))
	f.Add(Pack(p, false))
	f.Add([]byte{1, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		kind, p, err := Unpack(b)
		if err != nil {
			return
		}
		if len(p) > maxOpen {
			t.Fatal("too large:", len(p))
		}
		again, q, err := Unpack(Pack(p, true))
		if err != nil || again != kind || !bytes.Equal(p, q) {
			t.Fatal(kind, again, err)
		}
	})
}

func FuzzMessage(f *testing.F) {
	_, body := sample(f)
	f.Add(body)
	f.Add(MustMarshal(Message{V: 1, Ch: "bar", From: "a@b", Op: PUB, Act: "talk", B: "hi\nthere\u202e"}))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := DecodeMessage(b)
		if err != nil {
			return
		}
		if l := Line(m, &Seal{Host: "ackbar"}, LineInfo{N: 1}); bytes.ContainsAny([]byte(l), "\n\r") {
			t.Fatalf("a message takes two lines: %q", l)
		}
		c, err := Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		again, err := DecodeMessage(c)
		if err != nil || !bytes.Equal(MustMarshal(again), c) {
			t.Fatal("changed by a round trip:", err)
		}
	})
}

// Members open boxes that other members wrote, and owners paste invites.
func FuzzRoom(f *testing.F) {
	m, key := roomSample(f)
	f.Add(MustMarshal(m), sampleInvite().String())
	card, err := newCard(testKey(1), bytes.Repeat([]byte{7}, 32), key, 3, sampleRoom, "mira@ackbar", make([]byte, 16))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(card, InvitePrefix+"AAAA")
	f.Fuzz(func(t *testing.T, b []byte, invite string) {
		if i, err := ParseInvite(invite); err == nil {
			if again, err := ParseInvite(i.String()); err != nil || again.String() != i.String() {
				t.Fatal("changed by a round trip:", err)
			}
		}
		OpenCard(b, key, sampleRoom, "mira@ackbar")
		m, err := DecodeMessage(b)
		if err != nil || m.Box == nil || m.Check() != nil {
			return
		}
		if k, err := m.MessageKey(key); err == nil {
			m.Decrypt(k)
		}
	})
}
