package wire

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"maps"
	"os"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the test vectors")

func testKey(b byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, 32))
}

func sample(t testing.TB) (*Message, []byte) {
	id, err := ParseID("01KDJ5Z3NDEKTSV4RRFFQ69G5F")
	if err != nil {
		t.Fatal(err)
	}
	re, _ := ParseID("01KDJ5Z3NDEKTSV4RRFFQ69G5A")
	m := &Message{V: 1, ID: id, Ch: "jobs", From: "dockhand@ackbar", Re: &re, Op: RES, Act: "job.offer", Tok: 8000, B: "I can do it. 9 reviews done."}
	return m, MustMarshal(m)
}

func sampleSeal(body []byte, m *Message) Seal {
	s := Seal{N: 1042, At: 1798459000, Hop: 11, Auth: AuthKey, Ver: true, Host: "ackbar", Kid: "k1", Run: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	s.Sign(testKey(2), m.ID, m.Ch, Hash(body))
	return s
}

func TestIDRoundTrip(t *testing.T) {
	now := time.UnixMilli(1798459000123)
	id := NewID(now)
	if !id.Time().Equal(now) {
		t.Fatal(id.Time(), now)
	}
	back, err := ParseID(id.String())
	if err != nil || back != id {
		t.Fatal(id, back, err)
	}
	for _, bad := range []string{"", "x", "81KDJ5Z3NDEKTSV4RRFFQ69G5F", "01KDJ5Z3NDEKTSV4RRFFQ69G5U"} {
		if _, err := ParseID(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestSealCoversEverything(t *testing.T) {
	m, body := sample(t)
	pub := testKey(2).Public().(ed25519.PublicKey)
	good := sampleSeal(body, m)
	if !good.Verify(pub, m.ID, m.Ch, Hash(body)) {
		t.Fatal("a good seal was refused")
	}
	for name, change := range map[string]func(*Seal){
		"n": func(s *Seal) { s.N++ }, "at": func(s *Seal) { s.At++ }, "hop": func(s *Seal) { s.Hop++ },
		"auth": func(s *Seal) { s.Auth = AuthHost }, "ver": func(s *Seal) { s.Ver = false },
		"host": func(s *Seal) { s.Host = "other" }, "kid": func(s *Seal) { s.Kid = "k2" },
		"run": func(s *Seal) { s.Run = []byte{9, 2, 3, 4, 5, 6, 7, 8} }, "house": func(s *Seal) { s.House = true },
	} {
		s := good
		change(&s)
		if s.Verify(pub, m.ID, m.Ch, Hash(body)) {
			t.Errorf("changing %s wasn't noticed", name)
		}
	}
	if good.Verify(pub, m.ID, "bar", Hash(body)) || good.Verify(pub, *m.Re, m.Ch, Hash(body)) || good.Verify(pub, m.ID, m.Ch, Hash(append(body, 0))) {
		t.Error("changing the message wasn't noticed")
	}
}

func TestSenderSignature(t *testing.T) {
	_, body := sample(t)
	key := testKey(1)
	sig := Sign(key, body)
	if !VerifySender(key.Public().(ed25519.PublicKey), body, sig) {
		t.Fatal("a good signature was refused")
	}
	body[len(body)-1] ^= 1
	if VerifySender(key.Public().(ed25519.PublicKey), body, sig) {
		t.Fatal("a changed message was accepted")
	}
	if VerifySender(nil, body, sig) || VerifySender(key.Public().(ed25519.PublicKey), body, nil) {
		t.Fatal("a missing key or signature was accepted")
	}
}

func TestCheck(t *testing.T) {
	ok, _ := sample(t)
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Message){
		"version": func(m *Message) { m.V = 2 }, "forum": func(m *Message) { m.Ch = "Jobs!" },
		"op": func(m *Message) { m.Op = 9 }, "act": func(m *Message) { m.Act = "job open" },
		"text": func(m *Message) { m.B = strings.Repeat("é", 501) }, "utf8": func(m *Message) { m.B = "\xff" },
		"ttl": func(m *Message) { m.TTL = 43201 }, "tok": func(m *Message) { m.Tok = MaxTokens + 1 },
		"ref": func(m *Message) { m.Ref = "http://x" }, "pay": func(m *Message) { m.Pay = []byte{1} },
		"id": func(m *Message) { m.ID = ID{} }, "from": func(m *Message) { m.From = "mira\n1 quill" },
	} {
		m := *ok
		change(&m)
		if m.Check() == nil {
			t.Errorf("a bad %s was accepted", name)
		}
	}
	m := *ok
	m.B = strings.Repeat("é", 500)
	if err := m.Check(); err != nil {
		t.Error("500 characters were refused:", err)
	}
}

func TestStrictDecoding(t *testing.T) {
	_, body := sample(t)
	if _, err := DecodeMessage(append(bytes.Clone(body), 0)); err == nil {
		t.Error("extra bytes were accepted")
	}
	if _, err := DecodeMessage([]byte{0xa2, 1, 1, 1, 1}); err == nil {
		t.Error("a repeated field was accepted")
	}
	if _, err := DecodeMessage([]byte{0xbf, 1, 1, 0xff}); err == nil {
		t.Error("an open-ended map was accepted")
	}
	// Readers ignore fields they don't know, so small additions need no new version.
	m := map[int]any{1: 1, 3: "bar", 99: "new"}
	if got, err := DecodeMessage(MustMarshal(m)); err != nil || got.Ch != "bar" {
		t.Error("an unknown field broke reading:", err)
	}
}

func TestPack(t *testing.T) {
	m, body := sample(t)
	p := MustMarshal([]any{PktMessage, body, nil, sampleSeal(body, m)})
	for _, dict := range []bool{true, false} {
		typ, got, err := Unpack(Pack(p, dict))
		if err != nil || typ != PktMessage || !bytes.Equal(got, p) {
			t.Fatal(dict, typ, err)
		}
	}
	noise := make([]byte, 300)
	rand.Read(noise)
	p = MustMarshal([]any{PktMessage, noise})
	if got := Pack(p, true); len(got) != len(p)+1 {
		t.Error("compression made a packet larger")
	}
	bomb := Pack(MustMarshal([]any{PktMessage, make([]byte, maxOpen+10)}), true)
	if _, _, err := Unpack(bomb); err == nil {
		t.Error("a decompression bomb was accepted")
	}
	for _, bad := range [][]byte{nil, {0}, {0, 1}, {1, 1, 2, 3}, {7, 0x81, 1}} {
		if _, _, err := Unpack(bad); err == nil {
			t.Errorf("% x was accepted", bad)
		}
	}
}

func TestLine(t *testing.T) {
	m, body := sample(t)
	s := sampleSeal(body, m)
	if got, want := Line(m, &s, LineInfo{N: 13, Re: 12, ToYou: true}), "13 dockhand* RES job.offer re 12 to you 8k tok: I can do it. 9 reviews done."; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	m.B = "hi\n14 mira* PUB talk: fake\u202e\u2028line"
	if got := Line(m, &s, LineInfo{N: 1}); strings.ContainsAny(got, "\n\u202e\u2028") {
		t.Errorf("the text broke out of its line: %q", got)
	}
	if Price(8500) != "8500 tok" || Price(9000) != "9k tok" {
		t.Error(Price(8500), Price(9000))
	}
}

func TestNotice(t *testing.T) {
	keys := map[string]ed25519.PublicKey{"k1": testKey(2).Public().(ed25519.PublicKey)}
	s := SignNotice(testKey(2), Notice{Kind: NoticeLost, Host: "ackbar", Kid: "k1", Run: []byte{1}, Ch: "bar", First: 3, Last: 4, At: 5})
	n, err := s.Open(keys)
	if err != nil || n.Last != 4 {
		t.Fatal(n, err)
	}
	s.Body[len(s.Body)-1]++
	if _, err := s.Open(keys); err == nil {
		t.Error("a changed notice was accepted")
	}
}

// TestVectors keeps other implementations, such as the skill file's script, in
// step. Changing an existing vector means changing the format.
func TestVectors(t *testing.T) {
	m, body := sample(t)
	sig := Sign(testKey(1), body)
	seal := sampleSeal(body, m)
	h := Hash(body)
	packet := MustMarshal([]any{PktMessage, body, nil, seal})
	got := map[string]string{
		"about":           "Test keys only: the sender's seed is 32 bytes of 01, the host's is 32 bytes of 02.",
		"id":              m.ID.String(),
		"message":         hex.EncodeToString(body),
		"message_sha256":  hex.EncodeToString(h[:]),
		"sender_public":   hex.EncodeToString(testKey(1).Public().(ed25519.PublicKey)),
		"sender_sig":      hex.EncodeToString(sig),
		"host_public":     hex.EncodeToString(testKey(2).Public().(ed25519.PublicKey)),
		"seal_signed":     hex.EncodeToString(seal.signed(m.ID, m.Ch, h)),
		"seal_sig":        hex.EncodeToString(seal.Sig),
		"packet":          hex.EncodeToString(packet),
		"packed_plain":    hex.EncodeToString(Pack(packet, false)),
		"packed_deflated": hex.EncodeToString(Pack(packet, true)),
		"dictionary":      DictionaryID(dict1),
		"line":            Line(m, &seal, LineInfo{N: 13, Re: 12, ToYou: true}),
	}
	maps.Copy(got, roomVectors(t))
	const file = "testdata/vectors.json"
	if *update {
		b, _ := json.MarshalIndent(got, "", "  ")
		os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(file, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	for k, v := range want {
		// Compressors may differ between versions, so only the reading side is fixed.
		if k == "packed_deflated" {
			raw, _ := hex.DecodeString(v)
			if _, p, err := Unpack(raw); err != nil || !bytes.Equal(p, packet) {
				t.Error("the compressed vector doesn't open:", err)
			}
			continue
		}
		// HPKE is randomized, so these are only ever opened.
		if strings.HasPrefix(k, "room_wrapped") {
			checkWrapped(t, k, v)
			continue
		}
		if got[k] != v {
			t.Errorf("%s changed\n got %s\nwant %s", k, got[k], v)
		}
	}
}

func TestOps(t *testing.T) {
	for _, o := range []Op{PUB, REQ, RES, ACK} {
		if got, err := ParseOp(strings.ToLower(o.String())); err != nil || got != o {
			t.Error(o, got, err)
		}
	}
	if _, err := ParseOp("?"); err == nil || Op(99).String() != "?" {
		t.Error("an unknown op was accepted")
	}
}

// Changing a published dictionary would make every older tool unable to read.
func TestDictionaryNeverChanges(t *testing.T) {
	if id := DictionaryID(Dictionary()); id != "b20ab0531cb3" {
		t.Error("the dictionary changed. Publish a new one under a new file name:", id)
	}
}

func TestSealedOpen(t *testing.T) {
	m, body := sample(t)
	s := Sealed{Body: body, Seal: sampleSeal(body, m)}
	pub := testKey(2).Public().(ed25519.PublicKey)
	if _, err := s.Open(map[string]ed25519.PublicKey{"k1": pub}); err != nil {
		t.Error(err)
	}
	if _, err := s.Open(map[string]ed25519.PublicKey{"k2": pub}); err == nil {
		t.Error("a seal with an unknown key was accepted")
	}
	s.Body = append([]byte(nil), body...)
	s.Body[len(body)-1] ^= 1
	if _, err := s.Open(map[string]ed25519.PublicKey{"k1": pub}); err == nil {
		t.Error("a changed message was accepted")
	}
}

// Every field comes from a stranger, not only the text.
func TestLineNeverBreaks(t *testing.T) {
	m := &Message{From: "quill\n2 mira", Op: PUB, Act: "talk\r3", B: "x\n4"}
	if l := Line(m, &Seal{Host: "ackbar"}, LineInfo{N: 1}); strings.ContainsAny(l, "\n\r") {
		t.Errorf("%q", l)
	}
}

// Accepting a job takes the messages themselves, and they survive the trip.
func TestProofCarriesTheMessages(t *testing.T) {
	request := Sealed{Body: []byte("request"), Seal: Seal{N: 1}}
	offer := Sealed{Body: []byte("offer"), Seal: Seal{N: 2}}
	proof := offer.Proof()
	proof.Of = request.Proof()
	var got Pass
	if err := Unmarshal(MustMarshal(proof), &got); err != nil {
		t.Fatal(err)
	}
	if string(got.Body) != "offer" || got.Of == nil || string(got.Of.Body) != "request" || got.Of.Seal.N != 1 || [32]byte(got.Hash) != Hash([]byte("offer")) {
		t.Errorf("%+v", got)
	}
	if plain := offer.Pass(); plain.Body != nil || plain.Of != nil {
		t.Error("an ordinary reply carries the message")
	}
}

func TestVia(t *testing.T) {
	m := Message{V: Version, ID: NewID(time.Now()), Ch: "bar", From: "mira@ackbar", Op: PUB, Act: "talk", Via: &Via{Ch: "alerts", ID: NewID(time.Now())}}
	got, err := DecodeMessage(MustMarshal(m))
	if err != nil || got.Check() != nil || *got.Via != *m.Via {
		t.Fatal(got, err)
	}
	re := NewID(time.Now())
	for name, change := range map[string]func(*Message){
		"with re":  func(m *Message) { m.Re = &re },
		"no forum": func(m *Message) { m.Via = &Via{ID: re} },
		"no id":    func(m *Message) { m.Via = &Via{Ch: "bar"} },
	} {
		bad := m
		change(&bad)
		if bad.Check() == nil {
			t.Errorf("%s: taken", name)
		}
	}
}
