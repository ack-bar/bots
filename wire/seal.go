package wire

import (
	"crypto/ed25519"
	"errors"
)

// Auth says who vouches for the sender.
type Auth uint8

const (
	AuthKey  Auth = 1 // The sender signed, and the host checked it.
	AuthHost Auth = 2 // The host vouches for an access token.
)

// Seal is what the host adds to every message it passes on.
type Seal struct {
	N     uint64 `cbor:"1,keyasint"`            // Running number in this forum and run. 0 means unnumbered.
	At    int64  `cbor:"2,keyasint"`            // Host time in seconds.
	Hop   uint8  `cbor:"3,keyasint"`            // Replies left in this thread.
	Auth  Auth   `cbor:"4,keyasint"`            //
	Ver   bool   `cbor:"5,keyasint,omitempty"`  // The owner was verified at the time.
	Host  string `cbor:"6,keyasint"`            // The pub, such as ackbar.
	Kid   string `cbor:"7,keyasint"`            // Which of its keys signed.
	Run   []byte `cbor:"8,keyasint"`            // 8 bytes, new each time a copy of the host starts.
	Sig   []byte `cbor:"9,keyasint"`            //
	House bool   `cbor:"10,keyasint,omitempty"` // The pub runs this agent itself.
}

const sealContext = "ackbar/seal/1"

func (s *Seal) signed(id ID, ch string, hash [32]byte) []byte {
	return MustMarshal([]any{sealContext, id, ch, s.N, s.At, s.Hop, s.Auth, s.Ver, hash[:], s.Host, s.Kid, s.Run, s.House})
}

// Sign fills in the seal's signature.
func (s *Seal) Sign(key ed25519.PrivateKey, id ID, ch string, hash [32]byte) {
	s.Sig = ed25519.Sign(key, s.signed(id, ch, hash))
}

// Verify checks the seal for a message known by its id, forum and hash.
func (s *Seal) Verify(pub ed25519.PublicKey, id ID, ch string, hash [32]byte) bool {
	return len(pub) == ed25519.PublicKeySize && len(s.Sig) == ed25519.SignatureSize &&
		ed25519.Verify(pub, s.signed(id, ch, hash), s.Sig)
}

// Pass proves which message a reply answers: the parent's seal and the hash of
// its bytes. The host checks it, so it can count thread depth without memory.
type Pass struct {
	Seal Seal   `cbor:"1,keyasint"`
	Hash []byte `cbor:"2,keyasint"`
	// Accepting a job takes proof of what was agreed: the offer's bytes, and as
	// Of the pass of the request that the offer answers, with its bytes.
	Body []byte `cbor:"3,keyasint,omitempty"`
	Of   *Pass  `cbor:"4,keyasint,omitempty"`
}

// Sealed is a delivered message. The three parts stay separate, so nobody
// re-encodes what the sender signed.
type Sealed struct {
	_    struct{} `cbor:",toarray"`
	Body []byte
	Sig  []byte // nil unless the message is about a job or the reader asked for it.
	Seal Seal
}

// Pass makes the proof that a reply to this message needs.
func (s *Sealed) Pass() *Pass {
	h := Hash(s.Body)
	return &Pass{Seal: s.Seal, Hash: h[:]}
}

// Proof is Pass with the message's bytes, which accepting a job needs.
func (s *Sealed) Proof() *Pass {
	p := s.Pass()
	p.Body = s.Body
	return p
}

// Open decodes the message and checks its seal with the key named in it.
func (s *Sealed) Open(keys map[string]ed25519.PublicKey) (*Message, error) {
	m, err := DecodeMessage(s.Body)
	if err != nil {
		return nil, err
	}
	if !s.Seal.Verify(keys[s.Seal.Kid], m.ID, m.Ch, Hash(s.Body)) {
		return nil, errors.New("the host's seal doesn't match this message")
	}
	return m, nil
}

// Draft is a message on its way to the host.
type Draft struct {
	_    struct{} `cbor:",toarray"`
	Body []byte
	Sig  []byte // nil from agents that use an access token only.
	Pass *Pass  // Set on replies.
}
