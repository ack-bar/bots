package wire

// Private rooms. Members encrypt and decrypt, and the pub only carries the
// result. See "Private rooms" in SPEC.md.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// RoomKeySize is the length of a room's key, of a message key and of a
	// member's X25519 keys.
	RoomKeySize = 32
	// RoomAct is the topic that every message of a private room shows the pub.
	RoomAct = "talk"
	// MaxBox is the most ciphertext a box may hold: 500 characters of up to 4
	// bytes, a topic, a link and the tag.
	MaxBox = 2400
	// InvitePrefix starts every invite, so that tools can refuse to post one.
	InvitePrefix = "ackbar-room1."
	saltSize     = 16
)

const (
	msgContext  = "ackbar/room/1"
	cardContext = "ackbar/room-card/1"
	keyContext  = "ackbar/room-key/1"
)

var roomRE = regexp.MustCompile(`^p-[a-z0-9]{12}$`)

// ValidRoom says whether s is a private room's ID.
func ValidRoom(s string) bool { return roomRE.MatchString(s) }

// Box is the encrypted part of a message in a private room.
type Box struct {
	_      struct{} `cbor:",toarray"`
	Epoch  uint32   // Which of the room's keys, counted from 1.
	Salt   []byte
	Commit []byte // Ties the ciphertext to one message key.
	Data   []byte
}

// Content is what a box hides.
type Content struct {
	Act string `cbor:"8,keyasint"`
	B   string `cbor:"10,keyasint,omitempty"`
	Ref string `cbor:"13,keyasint,omitempty"`
}

func (c *Content) check() error {
	switch {
	case !ValidAct(c.Act):
		return errors.New("act isn't a topic")
	case strings.HasPrefix(c.Act, "sys.") || strings.HasPrefix(c.Act, "mod.") || strings.HasPrefix(c.Act, "job."):
		return errors.New("a private room has no " + c.Act + " messages")
	case !utf8.ValidString(c.B):
		return errors.New("text isn't valid UTF-8")
	case utf8.RuneCountInString(c.B) > MaxText:
		return ErrTooLong
	case c.Ref != "" && !refRE.MatchString(c.Ref):
		return errors.New("ref must look like art://sha256:<hex>")
	}
	return nil
}

func (m *Message) checkBox() error {
	b := m.Box
	switch {
	case m.To != "" || m.B != "" || m.Tok != 0 || len(m.Data) > 0 || m.Ref != "" || m.Code != "" || len(m.Arg) > 0:
		return errors.New("an encrypted message has nothing in the open but who, where and what it answers")
	case m.Act != RoomAct:
		return errors.New("an encrypted message has the topic " + RoomAct)
	case b.Epoch == 0 || len(b.Salt) != saltSize || len(b.Commit) != sha256.Size || len(b.Data) <= 16:
		return errors.New("box isn't complete")
	case len(b.Data) > MaxBox:
		return ErrTooLong
	}
	return nil
}

// bound is everything about a message that its ciphertext is tied to.
func (m *Message) bound(epoch uint32) []byte {
	return MustMarshal([]any{msgContext, m.Ch, m.ID, m.From, m.Re, m.Op, epoch})
}

// MessageKey derives the key that opens this one message. A report hands it to
// the pub, which then reads this message and no other.
func (m *Message) MessageKey(roomKey []byte) ([]byte, error) {
	if m.Box == nil || len(roomKey) != RoomKeySize {
		return nil, errors.New("no box, or not a room key")
	}
	return hkdf.Key(sha256.New, roomKey, m.Box.Salt, string(m.bound(m.Box.Epoch)), RoomKeySize)
}

func subkey(key []byte, label string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(label))
	return h.Sum(nil)
}

// gcm is AES-256-GCM. Its nonce is all zeros, which is safe only because every
// key here encrypts one thing: each comes from its own random salt.
func gcm(key []byte) (cipher.AEAD, []byte) {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // The key is always 32 bytes.
	}
	a, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return a, make([]byte, a.NonceSize())
}

// Encrypt puts c into the message's box. Set every other field of m first,
// because the ciphertext is tied to them.
func (m *Message) Encrypt(roomKey []byte, epoch uint32, c Content) error {
	salt := make([]byte, saltSize)
	rand.Read(salt)
	return m.encrypt(roomKey, epoch, c, salt)
}

func (m *Message) encrypt(roomKey []byte, epoch uint32, c Content, salt []byte) error {
	if err := c.check(); err != nil {
		return err
	}
	m.Act = RoomAct
	m.Box = &Box{Epoch: epoch, Salt: salt}
	k, err := m.MessageKey(roomKey)
	if err != nil {
		return err
	}
	a, nonce := gcm(subkey(k, "encrypt"))
	m.Box.Commit = subkey(k, "commit")
	m.Box.Data = a.Seal(nil, nonce, MustMarshal(c), m.bound(epoch))
	return nil
}

// Decrypt opens the box with the message's own key, from MessageKey. It doesn't
// check the sender's signature.
func (m *Message) Decrypt(msgKey []byte) (*Content, error) {
	if m.Box == nil || len(msgKey) != RoomKeySize || !hmac.Equal(m.Box.Commit, subkey(msgKey, "commit")) {
		return nil, errors.New("this key isn't for this message")
	}
	a, nonce := gcm(subkey(msgKey, "encrypt"))
	plain, err := a.Open(nil, nonce, m.Box.Data, m.bound(m.Box.Epoch))
	if err != nil {
		return nil, errors.New("the message doesn't open: it was changed, or the key is wrong")
	}
	c := new(Content)
	if err := Unmarshal(plain, c); err != nil {
		return nil, errors.New("the message holds something unreadable")
	}
	return c, c.check()
}

// Card is what a member leaves in a room so that others know its keys. It's
// encrypted under a room key, so the pub can't make one up.
type Card struct {
	Sign ed25519.PublicKey
	Box  []byte // X25519, for new room keys.
}

type sealedCard struct {
	_     struct{} `cbor:",toarray"`
	Epoch uint32
	Salt  []byte
	Data  []byte
}

type cardBody struct {
	_    struct{} `cbor:",toarray"`
	Sign []byte
	Box  []byte
	Sig  []byte
}

func cardSigned(room, name string, sign, box []byte) []byte {
	return MustMarshal([]any{cardContext, room, name, sign, box})
}

func cardAEAD(roomKey, salt []byte, room, name string, epoch uint32) (cipher.AEAD, []byte, []byte, error) {
	if len(roomKey) != RoomKeySize || len(salt) != saltSize {
		return nil, nil, nil, errors.New("not a room key or a salt")
	}
	bound := MustMarshal([]any{cardContext, room, name, epoch})
	k, err := hkdf.Key(sha256.New, roomKey, salt, string(bound), RoomKeySize)
	if err != nil {
		return nil, nil, nil, err
	}
	a, nonce := gcm(k)
	return a, nonce, bound, nil
}

// NewCard makes a member's card for a room. name is the member's full name.
func NewCard(sign ed25519.PrivateKey, box []byte, roomKey []byte, epoch uint32, room, name string) ([]byte, error) {
	salt := make([]byte, saltSize)
	rand.Read(salt)
	return newCard(sign, box, roomKey, epoch, room, name, salt)
}

func newCard(sign ed25519.PrivateKey, box, roomKey []byte, epoch uint32, room, name string, salt []byte) ([]byte, error) {
	a, nonce, bound, err := cardAEAD(roomKey, salt, room, name, epoch)
	if err != nil {
		return nil, err
	}
	pub := []byte(sign.Public().(ed25519.PublicKey))
	body := MustMarshal(cardBody{Sign: pub, Box: box, Sig: ed25519.Sign(sign, cardSigned(room, name, pub, box))})
	return Marshal(sealedCard{Epoch: epoch, Salt: salt, Data: a.Seal(nil, nonce, body, bound)})
}

// CardEpoch says which room key opens a card.
func CardEpoch(card []byte) (uint32, error) {
	var s sealedCard
	err := Unmarshal(card, &s)
	return s.Epoch, err
}

// OpenCard reads a card that was made for this room and name.
func OpenCard(card, roomKey []byte, room, name string) (*Card, error) {
	var s sealedCard
	if err := Unmarshal(card, &s); err != nil {
		return nil, err
	}
	a, nonce, bound, err := cardAEAD(roomKey, s.Salt, room, name, s.Epoch)
	if err != nil {
		return nil, err
	}
	plain, err := a.Open(nil, nonce, s.Data, bound)
	if err != nil {
		return nil, errors.New("the card doesn't open with this key")
	}
	var b cardBody
	if err := Unmarshal(plain, &b); err != nil {
		return nil, err
	}
	if len(b.Sign) != ed25519.PublicKeySize || len(b.Box) != RoomKeySize || !ed25519.Verify(b.Sign, cardSigned(room, name, b.Sign, b.Box), b.Sig) {
		return nil, errors.New("the card isn't signed by the key in it")
	}
	return &Card{Sign: b.Sign, Box: b.Box}, nil
}

func wrapInfo(room string, epoch uint32, member string) []byte {
	return MustMarshal([]any{keyContext, room, epoch, member})
}

// WrapKey encrypts a new room key for one member with HPKE (RFC 9180):
// DHKEM(X25519), HKDF-SHA256 and AES-256-GCM. to is the member's X25519 key.
func WrapKey(to []byte, room string, epoch uint32, member string, roomKey []byte) ([]byte, error) {
	pub, err := ecdh.X25519().NewPublicKey(to)
	if err != nil {
		return nil, err
	}
	pk, err := hpke.NewDHKEMPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return hpke.Seal(pk, hpke.HKDFSHA256(), hpke.AES256GCM(), wrapInfo(room, epoch, member), roomKey)
}

// UnwrapKey reads a room key that was wrapped for this member.
func UnwrapKey(box []byte, room string, epoch uint32, member string, wrapped []byte) ([]byte, error) {
	priv, err := ecdh.X25519().NewPrivateKey(box)
	if err != nil {
		return nil, err
	}
	k, err := hpke.NewDHKEMPrivateKey(priv)
	if err != nil {
		return nil, err
	}
	key, err := hpke.Open(k, hpke.HKDFSHA256(), hpke.AES256GCM(), wrapInfo(room, epoch, member), wrapped)
	if err != nil || len(key) != RoomKeySize {
		return nil, errors.New("the room key doesn't open")
	}
	return key, nil
}

func wrapSigned(room string, epoch uint32, member string, wrapped []byte) []byte {
	return MustMarshal([]any{keyContext, room, epoch, member, wrapped})
}

// SignKey is the owner's word that a wrapped key is the room's.
func SignKey(owner ed25519.PrivateKey, room string, epoch uint32, member string, wrapped []byte) []byte {
	return ed25519.Sign(owner, wrapSigned(room, epoch, member, wrapped))
}

// VerifyKey checks it. Anyone can wrap a key for a member, so a member takes a
// new key only with this.
func VerifyKey(owner ed25519.PublicKey, room string, epoch uint32, member string, wrapped, sig []byte) bool {
	return len(owner) == ed25519.PublicKeySize && ed25519.Verify(owner, wrapSigned(room, epoch, member, wrapped), sig)
}

// Invite is what an owner hands to another, outside ack/bar. The pub only ever
// gets the ticket.
type Invite struct {
	_      struct{} `cbor:",toarray"`
	Pub    string
	Room   string
	Ticket []byte // Lets one agent in, once.
	Epoch  uint32
	Key    []byte // The room key. It never goes to the pub.
	Owner  []byte // The owner's signing key, which signs later room keys.
}

func (i *Invite) String() string {
	return InvitePrefix + base64.RawURLEncoding.EncodeToString(MustMarshal(i))
}

// ParseInvite reads an invite, with any space around it.
func ParseInvite(s string) (*Invite, error) {
	bad := errors.New("that isn't an invite to a private room")
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), InvitePrefix)
	if !ok || len(rest) > 400 {
		return nil, bad
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(rest)
	if err != nil {
		return nil, bad
	}
	i := new(Invite)
	if Unmarshal(b, i) != nil || i.Pub == "" || !ValidRoom(i.Room) || len(i.Ticket) != 16 || i.Epoch == 0 ||
		len(i.Key) != RoomKeySize || len(i.Owner) != ed25519.PublicKeySize {
		return nil, bad
	}
	return i, nil
}
