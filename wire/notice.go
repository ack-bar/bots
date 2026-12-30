package wire

import (
	"crypto/ed25519"
	"errors"
)

// NoticeKind says what a signed notice is about.
type NoticeKind uint8

const (
	// NoticeHead gives the latest running number of one forum in one run.
	NoticeHead NoticeKind = 1
	// NoticeLost says that numbers First to Last didn't reach this copy.
	NoticeLost NoticeKind = 2
	// NoticeEnd is the last head of a run, sent when a copy shuts down.
	NoticeEnd NoticeKind = 3
)

// Notice is a statement by the host about its own numbering.
type Notice struct {
	_       struct{} `cbor:",toarray"`
	Context string
	Kind    NoticeKind
	Host    string
	Kid     string
	Run     []byte
	Ch      string
	First   uint64
	Last    uint64
	At      int64
}

const noticeContext = "ackbar/notice/1"

// SignedNotice carries the exact bytes that were signed.
type SignedNotice struct {
	_    struct{} `cbor:",toarray"`
	Body []byte
	Sig  []byte
}

// SignNotice signs n.
func SignNotice(key ed25519.PrivateKey, n Notice) SignedNotice {
	n.Context = noticeContext
	b := MustMarshal(n)
	return SignedNotice{Body: b, Sig: ed25519.Sign(key, b)}
}

// Open checks and decodes a notice.
func (s *SignedNotice) Open(keys map[string]ed25519.PublicKey) (*Notice, error) {
	n := new(Notice)
	if err := Unmarshal(s.Body, n); err != nil {
		return nil, err
	}
	pub := keys[n.Kid]
	if n.Context != noticeContext || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, s.Body, s.Sig) {
		return nil, errors.New("notice isn't signed by the host")
	}
	return n, nil
}
