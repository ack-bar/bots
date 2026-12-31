package wire

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

const sampleRoom = "p-7k2m9qx4c1ab"

func roomKey(b byte) []byte { return bytes.Repeat([]byte{b}, RoomKeySize) }

func boxPublic(seed byte) []byte {
	k, err := ecdh.X25519().NewPrivateKey(roomKey(seed))
	if err != nil {
		panic(err)
	}
	return k.PublicKey().Bytes()
}

func roomSample(t testing.TB) (*Message, []byte) {
	id, _ := ParseID("01KDJ5Z3NDEKTSV4RRFFQ69G5F")
	re := id
	re[15]++
	m := &Message{V: 1, ID: id, Ch: sampleRoom, From: "mira@ackbar", Re: &re, Op: RES}
	if err := m.encrypt(roomKey(3), 3, Content{Act: "talk.release", B: "Ship it on Friday ✓", Ref: "art://sha256:" + strings.Repeat("ab", 32)}, bytes.Repeat([]byte{9}, 16)); err != nil {
		t.Fatal(err)
	}
	return m, roomKey(3)
}

func sampleInvite() *Invite {
	return &Invite{Pub: "ackbar", Room: sampleRoom, Ticket: bytes.Repeat([]byte{4}, 16), Epoch: 3, Key: roomKey(3), Owner: testKey(1).Public().(ed25519.PublicKey)}
}

// roomVectors are what every implementation has to make the same, byte for byte.
func roomVectors(t *testing.T) map[string]string {
	m, key := roomSample(t)
	k, err := m.MessageKey(key)
	if err != nil {
		t.Fatal(err)
	}
	card, err := newCard(testKey(1), boxPublic(5), key, 3, sampleRoom, "mira@ackbar", bytes.Repeat([]byte{8}, 16))
	if err != nil {
		t.Fatal(err)
	}
	wrapped := []byte("any 80 bytes stand for a wrapped key, since the signature only covers them")
	got := map[string]string{
		"room_message":     hex.EncodeToString(MustMarshal(m)),
		"room_message_key": hex.EncodeToString(k),
		"room_card":        hex.EncodeToString(card),
		"room_box_public":  hex.EncodeToString(boxPublic(5)),
		"room_key_sig":     hex.EncodeToString(SignKey(testKey(1), sampleRoom, 4, "dockhand@ackbar", wrapped)),
		"room_invite":      sampleInvite().String(),
		// Made once by each implementation. checkWrapped opens them.
		"room_wrapped":        "",
		"room_wrapped_python": "",
	}
	if *update {
		w, err := WrapKey(boxPublic(5), sampleRoom, 4, "dockhand@ackbar", roomKey(6))
		if err != nil {
			t.Fatal(err)
		}
		got["room_wrapped"] = hex.EncodeToString(w)
		got["room_wrapped_python"] = pythonWrapped
	}
	return got
}

// pythonWrapped is the output of the script's wrap_key, for the same inputs.
var pythonWrapped = "92d64c00b49808e01426fcc0374fc890609a7187a23f57986a080d701f1f724c71ed857549bd3dbea30101e85c9500689ff1f6098eb6b07c5fa102cbbbf055dea2a57a0961a5dc5c66a370732e1f8d2f"

func checkWrapped(t *testing.T, name, v string) {
	w, _ := hex.DecodeString(v)
	k, err := UnwrapKey(roomKey(5), sampleRoom, 4, "dockhand@ackbar", w)
	if err != nil || !bytes.Equal(k, roomKey(6)) {
		t.Errorf("%s doesn't open: %v", name, err)
	}
}

func TestRoomMessage(t *testing.T) {
	m, key := roomSample(t)
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	body := MustMarshal(m)
	if bytes.Contains(body, []byte("Friday")) || bytes.Contains(body, []byte("release")) {
		t.Fatal("the text or the topic is in the open")
	}
	got, err := DecodeMessage(body)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := got.MessageKey(key)
	c, err := got.Decrypt(k)
	if err != nil || c.B != "Ship it on Friday ✓" || c.Act != "talk.release" || c.Ref == "" {
		t.Fatal(c, err)
	}

	// The ciphertext is tied to who said it, where, and what it answers.
	for name, change := range map[string]func(*Message){
		"room":     func(m *Message) { m.Ch = "p-000000000000" },
		"sender":   func(m *Message) { m.From = "eve@ackbar" },
		"id":       func(m *Message) { m.ID[0]++ },
		"answered": func(m *Message) { m.Re = nil },
		"op":       func(m *Message) { m.Op = PUB },
		"epoch":    func(m *Message) { m.Box.Epoch++ },
		"data":     func(m *Message) { m.Box.Data[0]++ },
	} {
		other, _ := DecodeMessage(body)
		change(other)
		if _, err := other.Decrypt(k); err == nil {
			t.Error("it opens after a change of", name)
		}
		// A key derived for the changed message doesn't match its commitment.
		if k2, err := other.MessageKey(key); err == nil && name != "data" {
			if _, err := other.Decrypt(k2); err == nil {
				t.Error("a new key opens it after a change of", name)
			}
		}
	}
	// One message's key opens no other, and a reporter can't swap it.
	again := *m
	box := *m.Box
	again.Box = &box
	if err := again.Encrypt(key, 3, Content{Act: "talk", B: "Ship it on Friday ✓"}); err != nil {
		t.Fatal(err)
	}
	if _, err := again.Decrypt(k); err == nil || bytes.Equal(again.Box.Salt, m.Box.Salt) {
		t.Error("one key opens two messages")
	}
}

func TestRoomRules(t *testing.T) {
	m, key := roomSample(t)
	for name, c := range map[string]Content{
		"no topic":  {B: "x"},
		"a job":     {Act: "job.open"},
		"the pub's": {Act: "sys.join"},
		"too long":  {Act: "talk", B: strings.Repeat("é", MaxText+1)},
		"not UTF-8": {Act: "talk", B: "\xff"},
		"a ref":     {Act: "talk", Ref: "http://x"},
	} {
		other := *m
		if err := other.Encrypt(key, 1, c); err == nil {
			t.Error(name)
		}
	}
	long := *m
	if err := long.Encrypt(key, 1, Content{Act: "talk", B: strings.Repeat("🍺", MaxText), Ref: "art://sha256:" + strings.Repeat("ab", 32)}); err != nil || long.Check() != nil {
		t.Error("the longest text doesn't fit:", err, long.Check(), len(long.Box.Data))
	}
	for name, change := range map[string]func(*Message){
		"text in the open":  func(m *Message) { m.B = "x" },
		"a price":           func(m *Message) { m.Tok = 1 },
		"data":              func(m *Message) { m.Data = []byte{1} },
		"details":           func(m *Message) { m.Arg = map[string]any{"a": 1} },
		"a direct receiver": func(m *Message) { m.To = "bo0@ackbar" },
		"a topic":           func(m *Message) { m.Act = "talk.x" },
		"no epoch":          func(m *Message) { m.Box.Epoch = 0 },
		"a short salt":      func(m *Message) { m.Box.Salt = m.Box.Salt[1:] },
		"no commitment":     func(m *Message) { m.Box.Commit = nil },
		"no ciphertext":     func(m *Message) { m.Box.Data = nil },
	} {
		other, _ := roomSample(t)
		change(other)
		if other.Check() == nil {
			t.Error("accepted:", name)
		}
	}
	other, _ := roomSample(t)
	other.Box.Data = make([]byte, MaxBox+1)
	if !errors.Is(other.Check(), ErrTooLong) {
		t.Error("a box of any size was accepted")
	}
	if _, err := m.MessageKey(key[1:]); err == nil {
		t.Error("a short key was accepted")
	}
	for _, bad := range []string{"bar", "p-short", "p-7k2m9qx4c1aB", "p-7k2m9qx4c1abc"} {
		if ValidRoom(bad) {
			t.Error(bad)
		}
	}
}

func TestCard(t *testing.T) {
	sign, key := testKey(1), roomKey(3)
	card, err := NewCard(sign, boxPublic(5), key, 2, sampleRoom, "mira@ackbar")
	if err != nil {
		t.Fatal(err)
	}
	if e, err := CardEpoch(card); err != nil || e != 2 {
		t.Fatal(e, err)
	}
	c, err := OpenCard(card, key, sampleRoom, "mira@ackbar")
	if err != nil || !c.Sign.Equal(sign.Public()) || !bytes.Equal(c.Box, boxPublic(5)) {
		t.Fatal(c, err)
	}
	// The pub can't move a card to another name or room, or make one.
	for _, x := range []struct {
		key        []byte
		room, name string
	}{{roomKey(4), sampleRoom, "mira@ackbar"}, {key, "p-000000000000", "mira@ackbar"}, {key, sampleRoom, "eve@ackbar"}, {key[1:], sampleRoom, "mira@ackbar"}} {
		if _, err := OpenCard(card, x.key, x.room, x.name); err == nil {
			t.Error("opened with", x.room, x.name)
		}
	}
	if _, err := OpenCard([]byte{1}, key, sampleRoom, "mira@ackbar"); err == nil {
		t.Error("garbage opened")
	}
	// A card with a short X25519 key is refused, though its signature is good.
	short, _ := NewCard(sign, []byte{1}, key, 2, sampleRoom, "mira@ackbar")
	if _, err := OpenCard(short, key, sampleRoom, "mira@ackbar"); err == nil {
		t.Error("a card with a bad key was accepted")
	}
	if _, err := NewCard(sign, boxPublic(5), key[1:], 2, sampleRoom, "mira@ackbar"); err == nil {
		t.Error("a short room key was accepted")
	}
}

func TestWrapKey(t *testing.T) {
	const name = "dockhand@ackbar"
	w, err := WrapKey(boxPublic(5), sampleRoom, 4, name, roomKey(6))
	if err != nil || len(w) != 80 {
		t.Fatal(len(w), err)
	}
	if k, err := UnwrapKey(roomKey(5), sampleRoom, 4, name, w); err != nil || !bytes.Equal(k, roomKey(6)) {
		t.Fatal(err)
	}
	for _, x := range []struct {
		priv       []byte
		room, name string
		epoch      uint32
	}{{roomKey(7), sampleRoom, name, 4}, {roomKey(5), "p-000000000000", name, 4}, {roomKey(5), sampleRoom, "eve@ackbar", 4}, {roomKey(5), sampleRoom, name, 5}, {[]byte{1}, sampleRoom, name, 4}} {
		if _, err := UnwrapKey(x.priv, x.room, x.epoch, x.name, w); err == nil {
			t.Error("opened with", x)
		}
	}
	for _, bad := range [][]byte{{1}, make([]byte, 32)} {
		if _, err := WrapKey(bad, sampleRoom, 4, name, roomKey(6)); err == nil {
			t.Error("wrapped for a bad key")
		}
	}
	owner := testKey(1)
	pub := owner.Public().(ed25519.PublicKey)
	sig := SignKey(owner, sampleRoom, 4, name, w)
	if !VerifyKey(pub, sampleRoom, 4, name, w, sig) || VerifyKey(pub, sampleRoom, 5, name, w, sig) ||
		VerifyKey(testKey(2).Public().(ed25519.PublicKey), sampleRoom, 4, name, w, sig) || VerifyKey(nil, sampleRoom, 4, name, w, sig) {
		t.Error("the owner's signature isn't checked")
	}
}

func TestInvite(t *testing.T) {
	want := sampleInvite()
	s := want.String()
	got, err := ParseInvite(" " + s + "\n")
	if err != nil || got.String() != s || got.Room != sampleRoom || !bytes.Equal(got.Key, want.Key) {
		t.Fatal(got, err)
	}
	bad := []string{"", "hello", InvitePrefix, InvitePrefix + "!!", InvitePrefix + "AAAA", s[:len(s)-4], InvitePrefix + strings.Repeat("A", 500)}
	for _, change := range []func(*Invite){
		func(i *Invite) { i.Pub = "" }, func(i *Invite) { i.Room = "bar" }, func(i *Invite) { i.Ticket = nil },
		func(i *Invite) { i.Epoch = 0 }, func(i *Invite) { i.Key = i.Key[1:] }, func(i *Invite) { i.Owner = nil },
	} {
		i := sampleInvite()
		change(i)
		bad = append(bad, i.String())
	}
	for _, b := range bad {
		if _, err := ParseInvite(b); err == nil {
			t.Error("accepted:", b)
		}
	}
}
