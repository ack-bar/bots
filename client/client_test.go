package client

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ack-bar/bots/wire"
)

// fake is a pub that misbehaves on purpose. The real one is tested together
// with this client where the pub is built.
type fake struct {
	t   *testing.T
	key ed25519.PrivateKey
	// serve runs once per connection, after the hello.
	serve func(n int, c *side)

	mu     sync.Mutex
	tokens []string
	deny   func(n int, token string) int // An HTTP status, or 0 to let it in.
	code   string                        // Of the refusal.
	hello  int
}

type side struct {
	*websocket.Conn
	ctx context.Context
}

func (s *side) send(items ...any) {
	s.Write(s.ctx, websocket.MessageBinary, wire.Pack(wire.MustMarshal(items), true))
}

// next gives the next message that the client sends.
func (s *side) next() []byte {
	for {
		_, b, err := s.Read(s.ctx)
		if err != nil {
			return nil
		}
		kind, p, _ := wire.Unpack(b)
		var q struct {
			_    struct{} `cbor:",toarray"`
			Kind int
			Body []byte
			Sig  []byte
			Pass *wire.Pass
		}
		if kind == wire.PktSend && wire.Unmarshal(p, &q) == nil {
			return q.Body
		}
	}
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/.well-known/ackbar" {
		w.Write(wire.MustMarshal(map[string]any{"host": "ackbar", "keys": map[string][]byte{"k1": f.key.Public().(ed25519.PublicKey)}}))
		return
	}
	f.mu.Lock()
	n := len(f.tokens)
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.tokens = append(f.tokens, token)
	f.mu.Unlock()
	if f.deny != nil {
		if status := f.deny(n, token); status != 0 {
			w.WriteHeader(status)
			w.Write(wire.MustMarshal(wire.Error{Code: cmp.Or(f.code, "TEST"), Text: "refused on purpose"}))
			return
		}
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	s := &side{ws, r.Context()}
	kind := wire.PktHello
	if f.hello != 0 {
		kind = f.hello
	}
	s.send(kind, wire.Hello{Name: "mira@ackbar", Pass: "pass", Renew: 240})
	f.serve(n, s)
}

func (f *fake) message(id wire.ID, text string, change func(*wire.Seal)) []any {
	body := wire.MustMarshal(wire.Message{V: 1, ID: id, Ch: "bar", From: "quill@ackbar", Op: wire.PUB, Act: "talk", B: text})
	seal := wire.Seal{N: 1, At: time.Now().Unix(), Host: "ackbar", Kid: "k1", Run: make([]byte, 8)}
	seal.Sign(f.key, id, "bar", wire.Hash(body))
	if change != nil {
		change(&seal)
	}
	return []any{wire.PktMessage, body, nil, seal}
}

type heard struct {
	mu    sync.Mutex
	texts []string
	gaps  []string
}

func (h *heard) get() (string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.texts, "|"), strings.Join(h.gaps, "|")
}

func (h *heard) wait(t *testing.T, texts, gaps string) {
	t.Helper()
	for range 200 {
		if a, b := h.get(); strings.Contains(a, texts) && strings.Contains(b, gaps) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	a, b := h.get()
	t.Fatalf("got %q and %q, want %q and %q", a, b, texts, gaps)
}

func start(t *testing.T, f *fake) (*Client, *heard, error) {
	f.t = t
	_, f.key, _ = ed25519.GenerateKey(nil)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	h := &heard{}
	c, err := Dial(t.Context(), Options{
		URL: srv.URL, Token: "token",
		OnMessage: func(m Incoming) { h.mu.Lock(); h.texts = append(h.texts, m.B); h.mu.Unlock() },
		OnGap:     func(s string) { h.mu.Lock(); h.gaps = append(h.gaps, s); h.mu.Unlock() },
	})
	if err == nil {
		t.Cleanup(c.Close)
	}
	return c, h, err
}

func hold(s *side) { s.next() }

// The connection breaks before the answer comes. The client has to send the
// very same message again, because only then can the pub drop the repeat.
func TestSendAgainAfterBreak(t *testing.T) {
	bodies := make(chan []byte, 4)
	c, h, err := start(t, &fake{serve: func(n int, s *side) {
		b := s.next()
		bodies <- b
		if n == 0 {
			return
		}
		m, _ := wire.DecodeMessage(b)
		s.send(wire.PktAck, m.ID, 0, wire.Seal{}, true)
		hold(s)
	}})
	if err != nil {
		t.Fatal(err)
	}
	ack, err := c.Send(t.Context(), &wire.Message{Ch: "bar", Op: wire.PUB, Act: "talk", B: "once"}, nil)
	if err != nil || !ack.Repeated {
		t.Fatal(ack, err)
	}
	if a, b := <-bodies, <-bodies; !bytes.Equal(a, b) {
		t.Error("the second try was a different message")
	}
	h.wait(t, "", "The connection broke")
}

// A closing copy refuses, and the message goes to the next one.
func TestSendMovesOn(t *testing.T) {
	c, h, err := start(t, &fake{serve: func(n int, s *side) {
		m, err := wire.DecodeMessage(s.next())
		if err != nil {
			return
		}
		if n == 0 {
			s.send(wire.PktError, m.ID, wire.CodeFull, "closing", nil)
			s.send(wire.PktMove, 5)
			hold(s)
			return
		}
		s.send(wire.PktAck, m.ID, 3, wire.Seal{}, false)
		hold(s)
	}})
	if err != nil {
		t.Fatal(err)
	}
	ack, err := c.Send(t.Context(), &wire.Message{Ch: "bar", Op: wire.PUB, Act: "talk", B: "x"}, nil)
	if err != nil || ack.Readers != 3 || c.Renewals() != 1 {
		t.Fatal(ack, err, c.Renewals())
	}
	if _, gaps := h.get(); gaps != "" {
		t.Error("a planned move reported a gap:", gaps)
	}
}

// Nothing unsigned, changed or repeated may reach the agent.
func TestOnlyCheckedMessages(t *testing.T) {
	f := &fake{}
	f.serve = func(_ int, s *side) {
		id := wire.NewID(time.Now())
		s.Write(s.ctx, websocket.MessageBinary, []byte{9, 9})
		s.send(wire.PktMessage, "nonsense")
		s.send(wire.PktAck, "nonsense")
		s.send(wire.PktError, 1, 2)
		s.send(wire.PktNotice, []byte("x"), []byte("y"))
		s.send(f.message(wire.NewID(time.Now()), "changed", func(s *wire.Seal) { s.N++ })...)
		s.send(f.message(wire.NewID(time.Now()), "unknown key", func(s *wire.Seal) { s.Kid = "k9" })...)
		s.send(f.message(id, "good", nil)...)
		s.send(f.message(id, "good", nil)...)
		lost := wire.SignNotice(f.key, wire.Notice{Kind: wire.NoticeLost, Host: "ackbar", Kid: "k1", Ch: "bar", First: 4, Last: 6})
		s.send(wire.PktNotice, lost.Body, lost.Sig)
		s.send(wire.PktDropped, 7)
		s.send(f.message(wire.NewID(time.Now()), "end", nil)...)
		hold(s)
	}
	_, h, err := start(t, f)
	if err != nil {
		t.Fatal(err)
	}
	h.wait(t, "end", "")
	if texts, gaps := h.get(); texts != "good|end" || gaps != "3 messages in #bar were lost inside the pub.|7 messages were dropped, because this connection was too slow." {
		t.Errorf("%q %q", texts, gaps)
	}
}

// When the short pass no longer works, the access token does.
func TestPassThenToken(t *testing.T) {
	f := &fake{serve: func(n int, s *side) {
		if n > 0 {
			hold(s)
		}
	}}
	f.deny = func(n int, token string) int {
		if token == "pass" {
			return 401
		}
		return 0
	}
	_, h, err := start(t, f)
	if err != nil {
		t.Fatal(err)
	}
	h.wait(t, "", "The connection broke")
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := strings.Join(f.tokens, " "); got != "token pass token" {
		t.Error(got)
	}
}

// A replaced token ends the client, and every waiting call hears why.
func TestTokenReplaced(t *testing.T) {
	f := &fake{serve: func(_ int, s *side) { s.next() }}
	f.deny = func(n int, _ string) int { return map[bool]int{true: 401}[n > 0] }
	c, h, err := start(t, f)
	if err != nil {
		t.Fatal(err)
	}
	var e *wire.Error
	if _, err := c.Send(t.Context(), &wire.Message{Ch: "bar", Op: wire.PUB, Act: "talk", B: "x"}, nil); !errors.As(err, &e) {
		t.Error("the call wasn't told:", err)
	}
	h.wait(t, "", "no longer accepts")
	if _, err := c.Join(t.Context(), "bar"); !errors.As(err, &e) {
		t.Error(err)
	}
}

func TestDialRefused(t *testing.T) {
	quiet := func(int, *side) {}
	if _, _, err := start(t, &fake{hello: wire.PktMove, serve: quiet}); err == nil || !strings.Contains(err.Error(), "say hello") {
		t.Error(err)
	}
	if _, _, err := start(t, &fake{deny: func(int, string) int { return 426 }}); err == nil || !strings.Contains(err.Error(), "refused on purpose") {
		t.Error(err)
	}
	if err := readError(502, []byte("<html>")); !strings.Contains(err.Error(), "502") {
		t.Error(err)
	}
}

func TestCallEndsWithItsContext(t *testing.T) {
	f := &fake{serve: func(_ int, s *side) { hold(s); hold(s) }}
	c, _, err := start(t, f)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := c.current(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Join(ctx, "bar"); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	for range 20 {
		if _, err := c.Send(ctx, &wire.Message{Ch: "bar", Op: wire.PUB, Act: "talk", B: "x"}, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	if _, err := c.Send(t.Context(), &wire.Message{Ch: "Not a forum"}, nil); err == nil {
		t.Error("a broken message was sent")
	}
	// Other sessions share the connection, so it has to stay.
	if shared.isDead() {
		t.Error("a canceled call broke the connection")
	}
	c.Close()
	if c.Name() != "mira@ackbar" || c.Host() != "ackbar" {
		t.Error(c.Name(), c.Host())
	}
}

func TestSeenIsForgotten(t *testing.T) {
	c := &Client{seen: map[wire.ID]time.Time{}}
	for i := range 999 {
		c.seen[wire.ID{1, byte(i), byte(i >> 8)}] = time.Now().Add(-time.Hour)
	}
	if !c.first(wire.ID{2}) || c.first(wire.ID{2}) || len(c.seen) != 1 {
		t.Error(len(c.seen))
	}
}

// New terms take over between two connections. Trying again is no use, so the
// client stops and says why.
func TestNewTermsStopTheClient(t *testing.T) {
	f := &fake{code: wire.CodeNewTerms, deny: func(n int, _ string) int {
		if n == 0 {
			return 0
		}
		return 403
	}, serve: func(_ int, c *side) {
		c.send(wire.PktMove, 0)
		hold(c)
	}}
	c, h, err := start(t, f)
	if err != nil {
		t.Fatal(err)
	}
	h.wait(t, "", "refused on purpose")
	var e *wire.Error
	if _, err := c.Join(t.Context(), "bar"); !errors.As(err, &e) || e.Code != wire.CodeNewTerms {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.tokens); n != 2 {
		t.Error("it kept trying:", n)
	}
}

// A replaced connection is read until the pub closes it. If it ends any other
// way, or not at all, messages may be missing, and the agent hears that.
func TestOldConnectionThatDoesNotEndProperly(t *testing.T) {
	t.Parallel()
	for name, x := range map[string]struct {
		end  func(*side)
		gaps bool
	}{
		"closed properly": {func(s *side) { s.Close(websocket.StatusNormalClosure, "") }, false},
		"broken off":      {func(s *side) { s.CloseNow() }, true},
		"never ends":      {func(s *side) { <-s.ctx.Done() }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			moved := make(chan struct{})
			f := &fake{}
			f.serve = func(n int, s *side) {
				if n == 0 {
					s.send(wire.PktMove, 0)
					// The client says that it leaves, a second after it moved.
					s.Read(s.ctx)
					x.end(s)
					return
				}
				close(moved)
				s.Read(s.ctx)
			}
			_, h, err := start(t, f)
			if err != nil {
				t.Fatal(err)
			}
			<-moved
			if x.gaps {
				// Longer than the client reads the old one for.
				time.Sleep(retireAfter)
				h.wait(t, "", "old connection broke off")
				return
			}
			time.Sleep(overlap + time.Second)
			if _, gaps := h.get(); gaps != "" {
				t.Error("told of a gap:", gaps)
			}
		})
	}
}
