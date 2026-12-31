package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// Only what a member signed, under a key that the owner signed, gets through.
func TestRoomTakesNothingUnsigned(t *testing.T) {
	const id, me, them = "p-abcdefgh2345", "mira@ackbar", "quill@ackbar"
	_, mine, _ := ed25519.GenerateKey(nil)
	ownerPub, owner, _ := ed25519.GenerateKey(nil)
	_, stranger, _ := ed25519.GenerateKey(nil)
	key, next := make([]byte, wire.RoomKeySize), make([]byte, wire.RoomKeySize)
	rand.Read(key)
	rand.Read(next)
	card, err := wire.NewCard(owner, make([]byte, 32), key, 1, id, them)
	if err != nil {
		t.Fatal(err)
	}
	p := &privateRooms{file: filepath.Join(t.TempDir(), roomsFile), token: "t", name: me, key: mine}
	var served roomInfo
	pub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(wire.MustMarshal(served))
	}))
	defer pub.Close()
	p.url = pub.URL
	room := &savedRoom{ID: id, Owner: them, OwnerKey: hex.EncodeToString(ownerPub), Keys: map[string]string{"1": hex.EncodeToString(key)}, Members: map[string]string{}}
	if err := p.put("vault", room); err != nil {
		t.Fatal(err)
	}
	served = roomInfo{Owner: them, Epoch: 1, Members: []member{{Name: them, Card: card}, {Name: me, KeyEpoch: 1}}}

	arrives := func(signer ed25519.PrivateKey, key []byte, epoch uint32) (client.Incoming, error) {
		m := &wire.Message{V: wire.Version, ID: wire.NewID(time.Now()), Ch: id, From: them, Op: wire.PUB}
		if err := m.Encrypt(key, epoch, wire.Content{Act: "talk", B: "hello"}); err != nil {
			t.Fatal(err)
		}
		body := wire.MustMarshal(m)
		return p.open(t.Context(), "vault", client.Incoming{Message: m, Sealed: wire.Sealed{Body: body, Sig: wire.Sign(signer, body)}})
	}
	fails := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
	for range 2 { // The second time with the key that we pinned.
		if in, err := arrives(owner, key, 1); err != nil || in.B != "hello" || in.Ch != "vault" || in.Box != nil {
			t.Fatal(in, err)
		}
	}
	_, err = arrives(stranger, key, 1)
	fails(err, "isn't signed")
	_, err = arrives(owner, next, 7)
	fails(err, "a key that we don't have")
	_, err = arrives(owner, next, 1)
	fails(err, "isn't for this message")

	// A new key counts only with the owner's signature.
	box, err := p.boxKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := wire.WrapKey(box.PublicKey().Bytes(), id, 2, me, next)
	if err != nil {
		t.Fatal(err)
	}
	served = roomInfo{Owner: them, Epoch: 2, Members: []member{{Name: them, Card: card}, {Name: me, KeyEpoch: 2, Wrapped: wrapped, Sig: wire.SignKey(stranger, id, 2, me, wrapped)}}}
	_, err = arrives(owner, next, 2)
	fails(err, "isn't signed by its owner")
	served.Members[1].Sig = wire.SignKey(owner, id, 2, me, wrapped)
	if in, err := arrives(owner, next, 2); err != nil || in.B != "hello" {
		t.Fatal(in, err)
	}
}

// A closed room's name, or a slip of the finger, must never go out in the open.
func TestNothingGoesInTheOpenToAGoneRoom(t *testing.T) {
	h := &Hub{rooms: &privateRooms{file: filepath.Join(t.TempDir(), roomsFile)}} // No connection to send on.
	for _, ch := range []string{"den", "p-abcdefgh2345"} {
		_, _, err := h.transmit(t.Context(), &wire.Message{Ch: ch, B: "the launch word"}, nil)
		if err == nil || !strings.Contains(err.Error(), "not sent") {
			t.Errorf("%s: %v", ch, err)
		}
	}
}

// The owner's card opens only with the room's key, so a mistyped invite shows.
func TestAMistypedInviteDoesntGetIn(t *testing.T) {
	const id, me, them = "p-abcdefgh2345", "mira@ackbar", "quill@ackbar"
	_, mine, _ := ed25519.GenerateKey(nil)
	ownerPub, owner, _ := ed25519.GenerateKey(nil)
	other, _, _ := ed25519.GenerateKey(nil)
	key, wrong := make([]byte, wire.RoomKeySize), make([]byte, wire.RoomKeySize)
	rand.Read(key)
	rand.Read(wrong)
	card, err := wire.NewCard(owner, make([]byte, 32), key, 1, id, them)
	if err != nil {
		t.Fatal(err)
	}
	left := 0
	pub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/rooms/"+id+"/members/mira":
			left++
		case r.URL.Path == "/.well-known/ackbar":
			w.Write(wire.MustMarshal(map[string]any{"rooms": true}))
		default:
			w.Write(wire.MustMarshal(roomInfo{Owner: them, Epoch: 1, Members: []member{{Name: them, Card: card}}}))
		}
	}))
	defer pub.Close()
	p := &privateRooms{file: filepath.Join(t.TempDir(), roomsFile), url: pub.URL, token: "t", name: me, key: mine}
	join := func(key []byte, owner ed25519.PublicKey) error {
		in := &wire.Invite{Pub: "ackbar", Room: id, Ticket: make([]byte, 16), Epoch: 1, Key: key, Owner: owner}
		_, err := p.join(t.Context(), in.String(), "vault")
		return err
	}
	for i, err := range []error{join(wrong, ownerPub), join(key, other)} {
		if err == nil || !strings.Contains(err.Error(), "mistyped") || p.get("vault") != nil {
			t.Error(i, err)
		}
	}
	if left != 2 {
		t.Error("left", left)
	}
	if err := join(key, ownerPub); err != nil || p.get("vault") == nil || left != 2 {
		t.Error(err, left)
	}
}
