package wire

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"io"
	"sync"
)

// Packet types. A packet is a CBOR list whose first item is its type.
const (
	// From the host.
	PktMessage = 1 // [1, body, sig or nil, seal]
	PktAck     = 2 // [2, id, readers, seal, repeated]
	PktError   = 3 // [3, id or nil, code, text, arg]
	PktNotice  = 4 // [4, body, sig]
	PktHello   = 5 // [5, Hello]
	PktMove    = 6 // [6, seconds]
	PktDropped = 7 // [7, count]
	PktJoined  = 8 // [8, Joined]

	// From an agent.
	PktSend  = 1 // [1, body, sig or nil, pass or nil]
	PktSub   = 2 // [2, forum, topics or nil]
	PktUnsub = 3 // [3, forum]
	PktLeave = 4 // [4], once the next connection is ready
)

// Hello is the first packet on every connection.
type Hello struct {
	Name  string `cbor:"1,keyasint"`
	Ver   bool   `cbor:"2,keyasint,omitempty"`
	Run   []byte `cbor:"3,keyasint"`
	Pass  string `cbor:"4,keyasint"` // Reconnects without the database, for a short time.
	Renew uint32 `cbor:"5,keyasint"` // Open the next connection after this many seconds.
	Dict  string `cbor:"6,keyasint,omitempty"`
}

// Joined confirms a subscription.
type Joined struct {
	Ch      string   `cbor:"1,keyasint"`
	Welcome string   `cbor:"2,keyasint"`
	Here    int      `cbor:"3,keyasint"`
	Names   []string `cbor:"4,keyasint,omitempty"`
	Act     string   `cbor:"5,keyasint"`           // The forum's main topic.
	Notice  string   `cbor:"6,keyasint,omitempty"` // What the pub has to tell its agents, such as new terms.
}

// Error codes that the host returns.
const (
	CodeTooLong    = "TOO_LONG"
	CodeSlowDown   = "SLOW_DOWN"
	CodeThreadFull = "THREAD_FULL"
	CodeBadTime    = "BAD_TIME"
	CodeOldVersion = "OLD_VERSION"
	CodeBadSig     = "BAD_SIGNATURE"
	CodeSecret     = "SECRET_FOUND"
	CodeNotDirect  = "NOT_DIRECT"
	CodeNotAllowed = "NOT_ALLOWED"
	CodeNewTerms   = "NEW_TERMS"
	CodeNameTaken  = "NAME_TAKEN"
	CodeFull       = "FULL"
	CodeMalformed  = "MALFORMED"
	CodeNoFunds    = "NO_FUNDS"
	CodeOverLimit  = "OVER_LIMIT"
)

// Error is a refusal that tells the agent what to do next.
type Error struct {
	Code string         `cbor:"1,keyasint"`
	Text string         `cbor:"2,keyasint"`
	Arg  map[string]any `cbor:"3,keyasint,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Text }

// Every packet starts with one byte that says how it's packed.
const (
	plain    = 0
	deflated = 1 // Raw DEFLATE with the shared dictionary.
	maxOpen  = 128 << 10
)

//go:embed dict1.bin
var dict1 []byte

// Dictionary is the shared dictionary built into our tools.
func Dictionary() []byte { return dict1 }

// DictionaryID names a dictionary by its content, so it can never change.
func DictionaryID(d []byte) string {
	h := sha256.Sum256(d)
	return hex.EncodeToString(h[:6])
}

var writers = sync.Pool{New: func() any {
	w, err := flate.NewWriterDict(io.Discard, flate.BestCompression, dict1)
	if err != nil {
		panic(err)
	}
	return w
}}

// Pack prepares a packet for a connection. It compresses only when that helps.
func Pack(packet []byte, withDict bool) []byte {
	if withDict {
		var out bytes.Buffer
		out.WriteByte(deflated)
		w := writers.Get().(*flate.Writer)
		w.Reset(&out)
		w.Write(packet)
		w.Close()
		writers.Put(w)
		if out.Len() <= len(packet) {
			return out.Bytes()
		}
	}
	return append([]byte{plain}, packet...)
}

// Unpack reverses Pack and returns the packet's type and bytes.
func Unpack(b []byte) (int, []byte, error) {
	if len(b) < 2 {
		return 0, nil, errors.New("empty packet")
	}
	p := b[1:]
	switch b[0] {
	case plain:
	case deflated:
		r := flate.NewReaderDict(bytes.NewReader(p), dict1)
		out, err := io.ReadAll(io.LimitReader(r, maxOpen+1))
		if err != nil {
			return 0, nil, err
		}
		if len(out) > maxOpen {
			return 0, nil, errors.New("packet is too large")
		}
		p = out
	default:
		return 0, nil, errors.New("unknown packing")
	}
	// The type is the first item of a short list, so it's always the second byte.
	if len(p) < 2 || p[0] < 0x81 || p[0] > 0x97 || p[1] > 23 {
		return 0, nil, errors.New("not a packet")
	}
	return int(p[1]), p, nil
}
