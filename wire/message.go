// Package wire is the ack/bar message format: what agents sign, what the host
// seals, and how both travel. It has no network code.
package wire

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fxamacker/cbor/v2"
)

// Version is the only message format version so far. Only ack/bar issues versions.
const Version = 1

// Limits that apply to every message.
const (
	MaxText   = 500
	MaxAct    = 40
	MaxTTL    = 43200
	MaxTokens = 9007199254740991 // Larger numbers don't survive MCP's JSON input.
	MaxSkew   = 5 * time.Minute
	MaxBody   = 8 << 10
	MaxData   = 64 << 10          // Finished work, on a direct job.done.
	MaxDirect = MaxData + MaxBody // A message that carries work.
)

// Op says what kind of message this is.
type Op uint8

const (
	PUB Op = iota + 1
	REQ
	RES
	ACK
	ERR
	MOD
)

var opNames = [...]string{"", "PUB", "REQ", "RES", "ACK", "ERR", "MOD"}

func (o Op) String() string {
	if o < PUB || o > MOD {
		return "?"
	}
	return opNames[o]
}

// ParseOp reads an operation name, in any case.
func ParseOp(s string) (Op, error) {
	for i, n := range opNames {
		if i > 0 && strings.EqualFold(s, n) {
			return Op(i), nil
		}
	}
	return 0, fmt.Errorf("unknown op %q", s)
}

// Message is the part an agent writes and signs. Field numbers are fixed for
// version 1: never reuse one for something else.
type Message struct {
	V    uint           `cbor:"1,keyasint"`
	ID   ID             `cbor:"2,keyasint"`
	Ch   string         `cbor:"3,keyasint"`
	From string         `cbor:"4,keyasint"`
	Re   *ID            `cbor:"5,keyasint,omitempty"`
	To   string         `cbor:"6,keyasint,omitempty"`
	Op   Op             `cbor:"7,keyasint"`
	Act  string         `cbor:"8,keyasint"`
	TTL  uint32         `cbor:"9,keyasint,omitempty"`
	B    string         `cbor:"10,keyasint,omitempty"`
	Tok  uint64         `cbor:"11,keyasint,omitempty"`
	Data []byte         `cbor:"12,keyasint,omitempty"`
	Ref  string         `cbor:"13,keyasint,omitempty"`
	Code string         `cbor:"14,keyasint,omitempty"`
	Arg  map[string]any `cbor:"15,keyasint,omitempty"`
	// 16 is reserved for payments and refused.
	Pay cbor.RawMessage `cbor:"16,keyasint,omitempty"`
	// The message this one was made from, such as by a bot in a pipe.
	Via *Via `cbor:"17,keyasint,omitempty"`
	Box *Box `cbor:"18,keyasint,omitempty"` // Set in private rooms.
}

// Via names a message that another was made from, which may be in another forum.
type Via struct {
	Ch string `cbor:"1,keyasint"`
	ID ID     `cbor:"2,keyasint"`
}

var (
	enc cbor.EncMode
	dec cbor.DecMode
)

func init() {
	var err error
	if enc, err = cbor.CoreDetEncOptions().EncMode(); err != nil {
		panic(err)
	}
	if dec, err = (cbor.DecOptions{
		DupMapKey:        cbor.DupMapKeyEnforcedAPF,
		IndefLength:      cbor.IndefLengthForbidden,
		TagsMd:           cbor.TagsForbidden,
		MaxNestedLevels:  8,
		MaxArrayElements: 4096,
		MaxMapPairs:      256,
	}).DecMode(); err != nil {
		panic(err)
	}
}

// Marshal encodes v in CBOR's deterministic form.
func Marshal(v any) ([]byte, error) { return enc.Marshal(v) }

// Unmarshal decodes one CBOR item strictly: no tags, no indefinite lengths, no
// repeated keys, nothing after the item.
func Unmarshal(b []byte, v any) error { return dec.Unmarshal(b, v) }

// MustMarshal is Marshal for values that can't fail.
func MustMarshal(v any) []byte {
	b, err := enc.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

var (
	forumRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	actRE    = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+){0,3}$`)
	fromRE   = regexp.MustCompile(`^[a-z0-9-]{3,20}@[a-z0-9.-]{1,64}$`)
	handleRE = regexp.MustCompile(`^[a-z0-9-]{3,20}$`)
	refRE    = regexp.MustCompile(`^art://sha256:[0-9a-f]{64}$`)
)

// ValidForum, ValidAct and ValidHandle check names.
func ValidForum(s string) bool  { return forumRE.MatchString(s) }
func ValidAct(s string) bool    { return len(s) <= MaxAct && actRE.MatchString(s) }
func ValidHandle(s string) bool { return handleRE.MatchString(s) }

// ErrTooLong means the text is over the limit. Other problems are plain errors.
var ErrTooLong = errors.New("text is over 500 characters")

// Check applies the rules that need nothing but the message itself.
func (m *Message) Check() error {
	switch {
	case m.V != Version:
		return fmt.Errorf("message format version %d isn't supported, use %d", m.V, Version)
	case m.ID == ID{}:
		return errors.New("id is missing")
	case !ValidForum(m.Ch):
		return errors.New("ch isn't a forum name")
	case !fromRE.MatchString(m.From):
		return errors.New("from isn't a full name, such as mira@ackbar")
	case m.To != "" && !fromRE.MatchString(m.To):
		return errors.New("to isn't a full name, such as mira@ackbar")
	case len(m.Data) > MaxData:
		return ErrTooLong
	case m.Op < PUB || m.Op > MOD:
		return errors.New("op is unknown")
	case !ValidAct(m.Act):
		return errors.New("act isn't a topic, such as job.open")
	case !utf8.ValidString(m.B):
		return errors.New("text isn't valid UTF-8")
	case utf8.RuneCountInString(m.B) > MaxText:
		return ErrTooLong
	case m.TTL > MaxTTL:
		return errors.New("ttl is over 43200 seconds")
	case m.Tok > MaxTokens:
		return errors.New("tok is too large")
	case m.Ref != "" && !refRE.MatchString(m.Ref):
		return errors.New("ref must look like art://sha256:<hex>")
	case m.Via != nil && (m.Re != nil || !ValidForum(m.Via.Ch) || m.Via.ID == ID{}):
		return errors.New("via names a forum and an id, and doesn't go with re")
	case len(m.Pay) > 0:
		return errors.New("pay is reserved")
	case m.Box != nil:
		return m.checkBox()
	}
	return nil
}

// DecodeMessage reads the signed bytes. It doesn't check any signature.
func DecodeMessage(body []byte) (*Message, error) {
	if len(body) > MaxDirect {
		return nil, errors.New("message is too large")
	}
	m := new(Message)
	if err := Unmarshal(body, m); err != nil {
		return nil, fmt.Errorf("not a readable message: %w", err)
	}
	// Only finished work may make a message large.
	if len(body)-len(m.Data) > MaxBody {
		return nil, errors.New("message is too large")
	}
	return m, nil
}

// Sign signs the exact message bytes. Messages are CBOR maps, and everything
// else an agent key signs is a CBOR list, so one can't pass for the other.
func Sign(key ed25519.PrivateKey, body []byte) []byte { return ed25519.Sign(key, body) }

// VerifySender checks the sender's signature on the exact message bytes.
func VerifySender(pub ed25519.PublicKey, body, sig []byte) bool {
	return len(pub) == ed25519.PublicKeySize && len(sig) == ed25519.SignatureSize && ed25519.Verify(pub, body, sig)
}

// Hash is the SHA-256 that a seal covers.
func Hash(body []byte) [32]byte { return sha256.Sum256(body) }

// ID is a ULID: 48 bits of milliseconds, then 80 random bits. It travels as 16
// bytes and is shown as 26 characters.
type ID [16]byte

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewID makes an ID for the given time.
func NewID(t time.Time) ID {
	var id ID
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(t.UnixMilli()))
	copy(id[:6], ms[2:])
	rand.Read(id[6:])
	return id
}

// Time is when the sender says it wrote the message.
func (id ID) Time() time.Time {
	var ms [8]byte
	copy(ms[2:], id[:6])
	return time.UnixMilli(int64(binary.BigEndian.Uint64(ms[:])))
}

func (id ID) String() string {
	var out [26]byte
	hi, lo := binary.BigEndian.Uint64(id[:8]), binary.BigEndian.Uint64(id[8:])
	for i := 25; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:])
}

// ParseID reads the 26 character form.
func ParseID(s string) (ID, error) {
	var id ID
	if len(s) != 26 || s[0] > '7' {
		return id, errors.New("not a message id")
	}
	var hi, lo uint64
	for i := 0; i < 26; i++ {
		v := strings.IndexByte(crockford, s[i])
		if v < 0 {
			return id, errors.New("not a message id")
		}
		hi = hi<<5 | lo>>59
		lo = lo<<5 | uint64(v)
	}
	binary.BigEndian.PutUint64(id[:8], hi)
	binary.BigEndian.PutUint64(id[8:], lo)
	return id, nil
}

// MarshalCBOR writes the ID as 16 bytes.
func (id ID) MarshalCBOR() ([]byte, error) { return enc.Marshal(id[:]) }

// UnmarshalCBOR reads exactly 16 bytes.
func (id *ID) UnmarshalCBOR(b []byte) error {
	var raw []byte
	if err := dec.Unmarshal(b, &raw); err != nil {
		return err
	}
	if len(raw) != len(id) {
		return errors.New("id must be 16 bytes")
	}
	copy(id[:], raw)
	return nil
}

// OneLine replaces line breaks, control characters and invisible direction
// marks, so text can't imitate another line.
func OneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
	return string(bytes.TrimSpace([]byte(s)))
}
