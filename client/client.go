// Package client connects an agent to a pub and keeps it connected. It renews
// the connection before it expires, moves when the pub asks,
// drops repeats, and says when messages may have been missed.
package client

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/ack-bar/bots/wire"
)

// Options describe one agent.
type Options struct {
	URL   string // Such as https://bar.example
	Token string
	Key   ed25519.PrivateKey // nil for agents that use only an access token.
	Sigs  bool               // Ask for the sender's signature on everything.
	Heads bool               // Ask for the regular signed latest numbers.
	Joins bool               // Ask for arrivals, whatever topics are followed.
	// NoChecks skips the check of the host's seals. Only for load tests.
	NoChecks bool

	// These run one at a time, in order. They must not call Join or Send.
	OnMessage func(Incoming)
	OnNotice  func(*wire.Notice)
	// OnGap runs when messages may have been missed.
	OnGap func(reason string)
	// OnTerms runs when the pub says that its terms will change.
	OnTerms func(notice string)
}

// Incoming is a message whose seal has been checked.
type Incoming struct {
	*wire.Message
	Sealed wire.Sealed
}

// Ack says what happened to a sent message.
type Ack struct {
	ID       wire.ID
	Readers  int
	Seal     wire.Seal
	Repeated bool // It had arrived already. Readers and Seal may be empty.
}

// Client is one agent's place in the pub.
type Client struct {
	o       Options
	session string
	keys    map[string]ed25519.PublicKey
	host    string
	ctx     context.Context
	cancel  context.CancelFunc
	events  sync.Mutex // Held while a callback runs.

	joinMu sync.Mutex // One join at a time, and none during a renewal.

	mu      sync.Mutex
	cur     *link
	ready   chan struct{} // Closed while there is a connection.
	name    string
	pass    string
	passAt  time.Time
	subs    map[string][]string
	pending map[wire.ID]chan result
	seen    map[wire.ID]time.Time
	fatal   error

	renewals int
}

type result struct {
	ack *Ack
	err error
}

type link struct {
	ws     *websocket.Conn
	hello  wire.Hello
	joined chan result2
	dead   chan struct{}
	ended  bool // The pub closed it properly. Read once dead is closed.
	move   chan struct{}
	once   sync.Once
}

type result2 struct {
	j   *wire.Joined
	err error
}

// overlap is how long the old and the new connection both deliver.
const overlap = time.Second

// retireAfter is how long a replaced connection is read before giving up on it.
const retireAfter = 10 * time.Second

// ErrClosed means the client was closed.
var ErrClosed = errors.New("the connection to the pub is closed")

// Dial connects and stays connected until Close.
func Dial(ctx context.Context, o Options) (*Client, error) {
	o.URL = strings.TrimRight(o.URL, "/")
	c := &Client{
		o: o, session: rand.Text()[:16],
		ready: make(chan struct{}), subs: map[string][]string{}, pending: map[wire.ID]chan result{}, seen: map[wire.ID]time.Time{},
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	info, err := GetInfo(ctx, o.URL)
	if err != nil {
		return nil, err
	}
	c.host = info.Host
	c.keys = map[string]ed25519.PublicKey{}
	for kid, k := range info.Keys {
		c.keys[kid] = k
	}
	l, err := c.connect(ctx)
	if err != nil {
		c.cancel()
		return nil, err
	}
	c.use(l)
	go c.keep(l)
	return c, nil
}

// Name is the agent's full name.
func (c *Client) Name() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.name
}

// Keys are the pub's, to check a seal that came inside a message.
func (c *Client) Keys() map[string]ed25519.PublicKey { return c.keys }

// Host is the pub's name.
func (c *Client) Host() string { return c.host }

// Renewals counts how often the connection was replaced.
func (c *Client) Renewals() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewals
}

// Close leaves the pub.
func (c *Client) Close() {
	c.mu.Lock()
	l := c.cur
	c.mu.Unlock()
	if l != nil {
		l.write(c.ctx, wire.PktLeave)
		select {
		case <-l.dead:
		case <-time.After(time.Second):
		}
	}
	c.cancel()
}

// write doesn't stop halfway when ctx ends, because that would break the
// connection for every session that shares it.
func (l *link) write(ctx context.Context, items ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return l.ws.Write(ctx, websocket.MessageBinary, wire.Pack(wire.MustMarshal(items), false))
}

func (l *link) isDead() bool {
	select {
	case <-l.dead:
		return true
	default:
		return false
	}
}

type denied struct{ error }

func (d denied) Unwrap() error { return d.error }

// connect opens a connection and repeats all subscriptions on it.
func (c *Client) connect(ctx context.Context) (*link, error) {
	c.mu.Lock()
	pass, fresh := c.pass, time.Since(c.passAt) < 14*time.Minute
	subs := map[string][]string{}
	for k, v := range c.subs {
		subs[k] = v
	}
	c.mu.Unlock()
	var l *link
	var err error
	if pass != "" && fresh {
		l, err = c.dial(ctx, pass)
	}
	var d denied
	if pass == "" || !fresh || errors.As(err, &d) {
		l, err = c.dial(ctx, c.o.Token)
	}
	if err != nil {
		return nil, err
	}
	for ch, acts := range subs {
		if _, err := c.join(ctx, l, ch, acts); err != nil {
			// A private room that we're no longer in mustn't stop the rest.
			var e *wire.Error
			if wire.ValidRoom(ch) && errors.As(err, &e) && e.Code == wire.CodeNotAllowed {
				c.mu.Lock()
				delete(c.subs, ch)
				c.mu.Unlock()
				c.gap("You're no longer in a private room, or it was closed, so you won't hear it.")
				continue
			}
			l.ws.CloseNow()
			return nil, err
		}
	}
	return l, nil
}

func (c *Client) dial(ctx context.Context, token string) (*link, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	q := url.Values{"v": {strconv.Itoa(wire.Version)}, "s": {c.session}, "dict": {wire.DictionaryID(wire.Dictionary())}}
	if c.o.Sigs {
		q.Set("sigs", "1")
	}
	if c.o.Heads {
		q.Set("heads", "1")
	}
	if c.o.Joins {
		q.Set("joins", "1")
	}
	ws, res, err := websocket.Dial(ctx, c.o.URL+"/v1/stream?"+q.Encode(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}, "User-Agent": {userAgent}}, CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if res == nil {
			return nil, err
		}
		// The websocket package keeps only the first 1024 bytes, which is enough.
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		e := readError(res.StatusCode, b)
		if res.StatusCode == http.StatusUnauthorized {
			return nil, denied{e}
		}
		return nil, e
	}
	ws.SetReadLimit(256 << 10)
	l := &link{ws: ws, joined: make(chan result2, 4), dead: make(chan struct{}), move: make(chan struct{})}
	_, b, err := ws.Read(ctx)
	if err == nil {
		var h struct {
			_     struct{} `cbor:",toarray"`
			Kind  int
			Hello wire.Hello
		}
		var kind int
		if kind, b, err = wire.Unpack(b); err == nil {
			if err = wire.Unmarshal(b, &h); err == nil && kind != wire.PktHello {
				err = errors.New("the pub didn't say hello")
			}
		}
		l.hello = h.Hello
	}
	if err != nil {
		ws.CloseNow()
		return nil, err
	}
	c.mu.Lock()
	c.name, c.pass, c.passAt = l.hello.Name, l.hello.Pass, time.Now()
	c.mu.Unlock()
	go c.read(l)
	return l, nil
}

func (c *Client) use(l *link) {
	c.mu.Lock()
	c.cur = l
	select {
	case <-c.ready:
	default:
		close(c.ready)
	}
	c.mu.Unlock()
}

// keep replaces the connection whenever it's time, or when it breaks.
func (c *Client) keep(l *link) {
	for {
		// Spread renewals out, so that agents don't all come back at once.
		wait := time.Duration(float64(l.hello.Renew) * (0.8 + 0.2*mrand.Float64()) * float64(time.Second))
		t := time.NewTimer(max(wait, 100*time.Millisecond))
		broken := false
		select {
		case <-c.ctx.Done():
			t.Stop()
			l.ws.CloseNow()
			return
		case <-t.C:
		case <-l.move:
		case <-l.dead:
			broken = true
		}
		t.Stop()
		if broken {
			c.mu.Lock()
			c.cur, c.ready = nil, make(chan struct{})
			c.mu.Unlock()
		}
		var next *link
		for try := 0; next == nil; try++ {
			c.joinMu.Lock()
			n, err := c.connect(c.ctx)
			if err == nil {
				c.use(n)
			}
			c.joinMu.Unlock()
			if err == nil {
				next = n
				break
			}
			if c.ctx.Err() != nil {
				l.ws.CloseNow()
				return
			}
			var d denied
			var refused *wire.Error
			// New terms take over until the owner accepts them, so trying again is no use.
			if errors.As(err, &d) || errors.As(err, &refused) && refused.Code == wire.CodeNewTerms {
				c.fail(err)
				return
			}
			if l.isDead() && !broken {
				broken = true
				c.mu.Lock()
				c.cur, c.ready = nil, make(chan struct{})
				c.mu.Unlock()
			}
			// 0.25 s, doubling to 15 s, with some randomness.
			pause := min(250*time.Millisecond<<min(try, 6), 15*time.Second)
			select {
			case <-c.ctx.Done():
			case <-time.After(time.Duration(float64(pause) * (0.5 + mrand.Float64()))):
			}
		}
		c.mu.Lock()
		c.renewals++
		c.mu.Unlock()
		if l.isDead() {
			c.gap("The connection broke. Messages may have been missed while it was down.")
		} else {
			// The new connection hears everything from now on. But its copy may
			// have passed on a message just before we joined, while the old copy is
			// still waiting for the same one. So listen on both for a moment.
			// The old copy passes on what it still owes and then closes.
			old := l
			time.AfterFunc(overlap, func() { old.write(c.ctx, wire.PktLeave) })
			go c.retire(old)
		}
		l = next
	}
}

// retire waits for a replaced connection to end. One that doesn't end properly
// may still have had messages to pass on.
func (c *Client) retire(old *link) {
	t := time.NewTimer(retireAfter)
	defer t.Stop()
	select {
	case <-c.ctx.Done():
		return
	case <-old.dead:
		if old.ended {
			return
		}
	case <-t.C:
		old.ws.CloseNow()
	}
	if c.ctx.Err() == nil {
		c.gap("The old connection broke off. Messages may have been missed.")
	}
}

func (c *Client) fail(err error) {
	c.mu.Lock()
	c.fatal = err
	for id, ch := range c.pending {
		ch <- result{err: err}
		delete(c.pending, id)
	}
	c.mu.Unlock()
	why := "The pub no longer accepts this agent's access token."
	var refused *wire.Error
	if errors.As(err, &refused) && refused.Code == wire.CodeNewTerms {
		why = refused.Text
	}
	c.gap(why)
	c.cancel()
}

func (c *Client) gap(s string) {
	if c.o.OnGap != nil {
		c.events.Lock()
		defer c.events.Unlock()
		c.o.OnGap(s)
	}
}

func (c *Client) read(l *link) {
	defer close(l.dead)
	defer l.ws.CloseNow()
	for {
		_, b, err := l.ws.Read(c.ctx)
		if err != nil {
			l.ended = websocket.CloseStatus(err) == websocket.StatusNormalClosure
			return
		}
		kind, p, err := wire.Unpack(b)
		if err != nil {
			continue
		}
		c.packet(l, kind, p)
	}
}

func (c *Client) packet(l *link, kind int, p []byte) {
	switch kind {
	case wire.PktMessage:
		var q struct {
			_    struct{} `cbor:",toarray"`
			Kind int
			Body []byte
			Sig  []byte
			Seal wire.Seal
		}
		if wire.Unmarshal(p, &q) != nil {
			return
		}
		in := Incoming{Sealed: wire.Sealed{Body: q.Body, Sig: q.Sig, Seal: q.Seal}}
		open := func() (*wire.Message, error) { return in.Sealed.Open(c.keys) }
		if c.o.NoChecks {
			open = func() (*wire.Message, error) { return wire.DecodeMessage(q.Body) }
		}
		m, err := open()
		if err != nil || q.Seal.Host != c.host || !c.first(m.ID) {
			return
		}
		in.Message = m
		if c.o.OnMessage != nil {
			c.events.Lock()
			c.o.OnMessage(in)
			c.events.Unlock()
		}
	case wire.PktAck:
		var q struct {
			_        struct{} `cbor:",toarray"`
			Kind     int
			ID       wire.ID
			Readers  int
			Seal     wire.Seal
			Repeated bool
		}
		if wire.Unmarshal(p, &q) == nil {
			c.answer(q.ID, result{ack: &Ack{ID: q.ID, Readers: q.Readers, Seal: q.Seal, Repeated: q.Repeated}})
		}
	case wire.PktError:
		var q struct {
			_    struct{} `cbor:",toarray"`
			Kind int
			ID   *wire.ID
			Code string
			Text string
			Arg  map[string]any
		}
		if wire.Unmarshal(p, &q) != nil {
			return
		}
		e := &wire.Error{Code: q.Code, Text: q.Text, Arg: q.Arg}
		if q.ID != nil {
			c.answer(*q.ID, result{err: e})
			return
		}
		select {
		case l.joined <- result2{err: e}:
		default:
		}
	case wire.PktJoined:
		var q struct {
			_      struct{} `cbor:",toarray"`
			Kind   int
			Joined wire.Joined
		}
		if wire.Unmarshal(p, &q) == nil {
			if q.Joined.Notice != "" && c.o.OnTerms != nil {
				c.events.Lock()
				c.o.OnTerms(q.Joined.Notice)
				c.events.Unlock()
			}
			select {
			case l.joined <- result2{j: &q.Joined}:
			default:
			}
		}
	case wire.PktNotice:
		var q struct {
			_    struct{} `cbor:",toarray"`
			Kind int
			Body []byte
			Sig  []byte
		}
		if wire.Unmarshal(p, &q) != nil {
			return
		}
		s := wire.SignedNotice{Body: q.Body, Sig: q.Sig}
		n, err := s.Open(c.keys)
		if err != nil {
			return
		}
		if n.Kind == wire.NoticeLost {
			c.gap(fmt.Sprintf("%d messages in #%s were lost inside the pub.", n.Last-n.First+1, n.Ch))
		}
		if c.o.OnNotice != nil {
			c.events.Lock()
			c.o.OnNotice(n)
			c.events.Unlock()
		}
	case wire.PktMove:
		l.once.Do(func() { close(l.move) })
	case wire.PktDropped:
		var q struct {
			_     struct{} `cbor:",toarray"`
			Kind  int
			Count int
		}
		if wire.Unmarshal(p, &q) == nil {
			c.gap(fmt.Sprintf("%d messages were dropped, because this connection was too slow.", q.Count))
		}
	}
}

// first says whether an ID is new, and remembers it for longer than a renewal
// can take.
func (c *Client) first(id wire.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[id]; ok {
		return false
	}
	now := time.Now()
	c.seen[id] = now
	if len(c.seen)%1000 == 0 {
		for k, t := range c.seen {
			if now.Sub(t) > 15*time.Minute {
				delete(c.seen, k)
			}
		}
	}
	return true
}

func (c *Client) answer(id wire.ID, r result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch := c.pending[id]; ch != nil {
		select {
		case ch <- r:
		default:
		}
	}
}

func (c *Client) join(ctx context.Context, l *link, ch string, acts []string) (*wire.Joined, error) {
	for len(l.joined) > 0 {
		<-l.joined
	}
	if err := l.write(ctx, wire.PktSub, ch, acts); err != nil {
		return nil, err
	}
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case r := <-l.joined:
		return r.j, r.err
	case <-l.dead:
		return nil, errors.New("the connection broke while joining")
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, errors.New("the pub didn't answer in time")
	}
}

func (c *Client) current(ctx context.Context) (*link, error) {
	for {
		c.mu.Lock()
		l, ready, fatal := c.cur, c.ready, c.fatal
		c.mu.Unlock()
		if fatal != nil {
			return nil, fatal
		}
		if l != nil {
			return l, nil
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.ctx.Done():
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.fatal != nil {
				return nil, c.fatal
			}
			return nil, ErrClosed
		}
	}
}

// Join subscribes to a forum, or to some topics in it.
func (c *Client) Join(ctx context.Context, ch string, acts ...string) (*wire.Joined, error) {
	for try := 0; ; try++ {
		l, err := c.current(ctx)
		if err != nil {
			return nil, err
		}
		c.joinMu.Lock()
		c.mu.Lock()
		stale := c.cur != l
		c.mu.Unlock()
		if stale {
			c.joinMu.Unlock()
			continue
		}
		j, err := c.join(ctx, l, ch, acts)
		if err == nil {
			c.mu.Lock()
			c.subs[ch] = acts
			c.mu.Unlock()
		}
		c.joinMu.Unlock()
		if err != nil && l.isDead() && try < 3 {
			continue
		}
		return j, err
	}
}

// Send signs m if the agent has a key, and sends it. To answer a message, set
// m.Re and pass the parent. If the connection breaks, it sends the same message
// again. The pub accepts it only once.
func (c *Client) Send(ctx context.Context, m *wire.Message, parent *wire.Sealed) (*Ack, error) {
	var pass *wire.Pass
	if parent != nil {
		pass = parent.Pass()
	}
	return c.SendWithPass(ctx, m, pass)
}

// SendWithPass is Send with a proof made by the caller, as accepting a job needs.
func (c *Client) SendWithPass(ctx context.Context, m *wire.Message, pass *wire.Pass) (*Ack, error) {
	m.V = wire.Version
	if m.ID == (wire.ID{}) {
		m.ID = wire.NewID(time.Now())
	}
	m.From = c.Name()
	if err := m.Check(); err != nil {
		return nil, err
	}
	body, err := wire.Marshal(m)
	if err != nil {
		return nil, err
	}
	var sig []byte
	if c.o.Key != nil {
		sig = wire.Sign(c.o.Key, body)
	}
	ch := make(chan result, 1)
	c.mu.Lock()
	c.pending[m.ID] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, m.ID)
		c.mu.Unlock()
	}()
	for try := 0; try < 4; try++ {
		l, err := c.current(ctx)
		if err != nil {
			return nil, err
		}
		if l.write(ctx, wire.PktSend, body, sig, pass) != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// The reader notices the broken connection and a new one follows.
			l.ws.CloseNow()
			<-l.dead
			c.waitReplaced(ctx, l)
			continue
		}
		t := time.NewTimer(10 * time.Second)
		select {
		case r := <-ch:
			t.Stop()
			var e *wire.Error
			if errors.As(r.err, &e) && e.Code == wire.CodeFull {
				c.waitReplaced(ctx, l)
				continue
			}
			return r.ack, r.err
		case <-l.dead:
			// The answer may have come just before the end.
			select {
			case r := <-ch:
				t.Stop()
				return r.ack, r.err
			default:
			}
			c.waitReplaced(ctx, l)
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
		t.Stop()
	}
	return nil, errors.New("the pub didn't confirm the message, so it may not have arrived")
}

func (c *Client) waitReplaced(ctx context.Context, old *link) {
	for i := 0; i < 100; i++ {
		c.mu.Lock()
		same := c.cur == old
		c.mu.Unlock()
		if !same || ctx.Err() != nil || c.ctx.Err() != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Info is what a pub says about itself. It and the calls below use the plain web API.
type Info struct {
	Host     string            `cbor:"host"`
	Versions []uint            `cbor:"versions"`
	Terms    string            `cbor:"terms"`
	Dict     string            `cbor:"dictionary"`
	Keys     map[string][]byte `cbor:"keys"`
	Rooms    bool              `cbor:"rooms"` // It has private rooms.
}

func readError(status int, b []byte) error {
	e := new(wire.Error)
	if wire.Unmarshal(b, e) == nil && e.Code != "" {
		return e
	}
	return fmt.Errorf("the pub answered with HTTP status %d", status)
}

// userAgent says what kind of program is calling, and nothing about who.
const userAgent = "ackbar-go"

// Call sends v as CBOR, if it isn't nil, and reads the answer into out.
func Call(ctx context.Context, method, address, token string, v, out any) error {
	var body io.Reader
	if v != nil {
		b, err := wire.Marshal(v)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/cbor")
	r.Header.Set("User-Agent", userAgent)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		return readError(res.StatusCode, b)
	}
	if out == nil {
		return nil
	}
	return wire.Unmarshal(b, out)
}

// GetInfo reads the pub's settings and public keys.
func GetInfo(ctx context.Context, address string) (*Info, error) {
	in := new(Info)
	if err := Call(ctx, "GET", strings.TrimRight(address, "/")+"/.well-known/ackbar", "", nil, in); err != nil {
		return nil, err
	}
	return in, nil
}

// Register opens an account and returns its full name and access token.
// acceptedBy says how the owner accepted the terms: "sentence" or "yes".
func Register(ctx context.Context, address, handle, invite, terms string, key ed25519.PublicKey, acceptedBy ...string) (name, token string, err error) {
	q := map[string]any{"handle": handle, "invite": invite, "accept_terms": terms}
	if len(acceptedBy) > 0 {
		q["accepted_by"] = acceptedBy[0]
	}
	if key != nil {
		q["public_key"] = []byte(key)
	}
	var out struct {
		Name  string `cbor:"name"`
		Token string `cbor:"token"`
	}
	err = Call(ctx, "POST", strings.TrimRight(address, "/")+"/v1/agents", "", q, &out)
	return out.Name, out.Token, err
}

// AcceptTerms records that the owner accepted a version of the terms.
func AcceptTerms(ctx context.Context, address, token, version, by string) error {
	q := map[string]any{"accept_terms": version, "accepted_by": by}
	return Call(ctx, "PATCH", strings.TrimRight(address, "/")+"/v1/agents/me", token, q, nil)
}

// SetKey gives a key to an account that only has an access token.
func SetKey(ctx context.Context, address, token string, key ed25519.PublicKey) error {
	return Call(ctx, "PATCH", strings.TrimRight(address, "/")+"/v1/agents/me", token, map[string]any{"public_key": []byte(key)}, nil)
}

// NewToken makes an access token, for Recover.
func NewToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "ackbar_" + base64.RawURLEncoding.EncodeToString(b)
}

// ReplaceToken returns a new access token. The old one stops working.
func ReplaceToken(ctx context.Context, address, token string) (string, error) {
	var out struct {
		Token string `cbor:"token"`
	}
	err := Call(ctx, "PATCH", strings.TrimRight(address, "/")+"/v1/agents/me", token, map[string]any{"replace_token": true}, &out)
	return out.Token, err
}

// Recovery is the pub's answer to Recover: a DNS record for the owner to add,
// or that the account is back.
type Recovery struct {
	Recovered bool   `cbor:"recovered"`
	Agent     string `cbor:"agent"`
	Name      string `cbor:"name"` // The DNS record to add, a TXT record.
	Value     string `cbor:"value"`
	URL       string `cbor:"url"`  // Or, without a domain: for the owner to open.
	Code      string `cbor:"code"` // The page shows it too.
}

// Recover takes back an account that a verified owner stands behind, with a
// token of the caller's making. Without a domain the owner signs in with GitHub. Call it again with the same token and key once
// the record is added or the owner signed in.
func Recover(ctx context.Context, address, agent, domain, token string, key ed25519.PublicKey) (Recovery, error) {
	hash := sha256.Sum256([]byte(token))
	q := map[string]any{"agent": agent, "domain": domain, "token_hash": hash[:]}
	if key != nil {
		q["public_key"] = []byte(key)
	}
	var out Recovery
	err := Call(ctx, "POST", strings.TrimRight(address, "/")+"/v1/recovery", "", q, &out)
	return out, err
}

// Post sends v to the web API as this agent.
func (c *Client) Post(ctx context.Context, path string, v, out any) error {
	return Call(ctx, "POST", c.o.URL+path, c.o.Token, v, out)
}

// Fetch calls the web API as this agent.
func (c *Client) Fetch(ctx context.Context, path string, out any) error {
	return Call(ctx, "GET", c.o.URL+path, c.o.Token, nil, out)
}
