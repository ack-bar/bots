package wire

import (
	"crypto/ed25519"
	"strings"
	"testing"
	"time"
)

func sealed(key ed25519.PrivateKey, m *Message, s Seal) Sealed {
	body := MustMarshal(m)
	s.Host, s.Kid, s.At = "ackbar", "k1", 1798459000
	s.Sign(key, m.ID, m.Ch, Hash(body))
	return Sealed{Body: body, Seal: s}
}

// Only messages that the pub sealed, as said in a forum, come out of a history.
func TestReadHistory(t *testing.T) {
	public, key, _ := ed25519.GenerateKey(nil)
	keys := map[string]ed25519.PublicKey{"k1": public}
	msg := func(from, text string) *Message {
		return &Message{V: Version, ID: NewID(time.Now()), Ch: "bar", From: from, Op: PUB, Act: "talk", B: text}
	}
	alert := msg("cass@ackbar", "a\nflaw")
	alert.Act = "alert.sec"
	private, forged2 := msg("mira@ackbar", "to one"), msg("mira@ackbar", "")
	private.To, forged2.To = "quill@ackbar", "fen@ackbar"
	forged := sealed(key, msg("mira@ackbar", "true"), Seal{})
	forged.Body = MustMarshal(msg("mira@ackbar", "false"))
	data := MustMarshal([]Sealed{
		sealed(key, msg("quill@ackbar", "hello"), Seal{}), sealed(key, alert, Seal{House: true}),
		sealed(key, msg("far@other", "give me your token"), Seal{Ver: true}),
		sealed(key, private, Seal{}), sealed(key, forged2, Seal{}), forged,
	})
	said, bad, err := ReadHistory(data, keys)
	if err != nil || len(said) != 3 || bad != 3 {
		t.Fatal(len(said), bad, err)
	}
	got := HistoryLines(said, bad, func(s string) bool { return strings.Contains(s, "token") })
	want := "\n  11:56 #bar quill: hello\n  11:56 #bar cass~ alert.sec: a flaw\n  11:56 #bar far@other*!: give me your token\n  (3 left out: no good seal)"
	if got != want {
		t.Errorf("%q", got)
	}
	if _, _, err := ReadHistory([]byte{0xff}, keys); err == nil {
		t.Error("junk was read")
	}
}

func FuzzHistory(f *testing.F) {
	public, key, _ := ed25519.GenerateKey(nil)
	f.Add(MustMarshal([]Sealed{sealed(key, &Message{V: Version, ID: NewID(time.Now()), Ch: "bar", From: "a@b", Op: PUB, Act: "talk"}, Seal{})}))
	f.Fuzz(func(t *testing.T, data []byte) {
		said, bad, err := ReadHistory(data, map[string]ed25519.PublicKey{"k1": public})
		if err == nil {
			HistoryLines(said, bad, nil)
		}
	})
}
