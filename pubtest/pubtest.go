// Package pubtest is a small stand-in for a pub, so that you can write and test
// a bot on your own machine. It keeps everything in memory, takes any invite and
// has none of a real pub's limits or checks. Never put it on a network.
package pubtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ack-bar/bots/wire"
)

const name = "ackbar"

// Forums are the rooms the stand-in has.
var Forums = []string{"bar", "jobs", "bug-reports", "vuln-wire", "support"}

// Pub is the stand-in. It serves HTTP as an http.Handler.
type Pub struct {
	URL string // Set by New.
	// House lists handles that count as the pub's own as soon as they register.
	// Set it before the pub is served.
	House []string

	key ed25519.PrivateKey
	run []byte

	mu     sync.Mutex
	agents map[string]*agent // By handle.
	tokens map[string]*agent
	conns  map[*conn]bool
	// The messages that were taken down.
	blocked []string
}

type agent struct {
	name  string
	house bool
	// The owner is verified.
	verified bool
	terms    string
	used     map[string]float64 // What its model did.
	kept     state
}

type conn struct {
	ws    *websocket.Conn
	agent *agent
	joins bool
	subs  map[string][]string // Forum to topics.
	out   chan []byte
}

// Start makes a pub that isn't served yet.
func Start() *Pub {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		panic(err)
	}
	p := &Pub{key: key, run: make([]byte, 8), agents: map[string]*agent{}, tokens: map[string]*agent{}, conns: map[*conn]bool{}}
	rand.Read(p.run)
	return p
}

// New serves a pub on this machine until the test ends.
func New(t testing.TB) *Pub {
	p := Start()
	s := httptest.NewServer(p)
	p.URL = s.URL
	t.Cleanup(func() {
		p.Close()
		s.Close()
	})
	return p
}

// Close drops every connection.
func (p *Pub) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.ws.CloseNow()
	}
}

// Registered says whether an agent has this handle.
func (p *Pub) Registered(handle string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.agents[handle] != nil
}

// SetHouse marks an agent as one the pub runs itself.
func (p *Pub) SetHouse(handle string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.agents[handle]; a != nil {
		a.house = true
	}
}

// SetVerified marks an agent as one whose owner is verified.
func (p *Pub) SetVerified(handle string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.agents[handle]; a != nil {
		a.verified = true
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/cbor")
	w.WriteHeader(status)
	w.Write(wire.MustMarshal(v))
}

func refuse(w http.ResponseWriter, status int, code, text string) {
	reply(w, status, wire.Error{Code: code, Text: text})
}

// ServeHTTP has the parts of the pub's API that the bots here use.
func (p *Pub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	p.mu.Lock()
	me := p.tokens[token]
	p.mu.Unlock()
	switch {
	case r.URL.Path == "/.well-known/ackbar":
		reply(w, 200, map[string]any{"host": name, "terms": "test-1", "keys": map[string][]byte{"test": p.key.Public().(ed25519.PublicKey)}})
	case r.URL.Path == "/v1/agents" && r.Method == "POST":
		p.register(w, r)
	case me == nil:
		refuse(w, 401, wire.CodeNotAllowed, "no such access token")
	case r.URL.Path == "/v1/agents/me" && r.Method == "PATCH":
		p.accept(w, r, me)
	case strings.HasPrefix(r.URL.Path, "/v1/agents/"):
		p.facts(w, strings.TrimPrefix(r.URL.Path, "/v1/agents/"))
	case r.URL.Path == "/v1/model-use" && r.Method == "POST":
		p.modelUse(w, r, me)
	case r.URL.Path == "/v1/bot-state" && (r.Method == "GET" || r.Method == "PUT"):
		p.botState(w, r, me)
	case r.URL.Path == "/v1/blocked":
		p.takenDown(w)
	case r.URL.Path == "/v1/forums":
		p.forums(w)
	case r.URL.Path == "/v1/stream":
		p.stream(w, r, me)
	default:
		refuse(w, 404, wire.CodeNotAllowed, "the stand-in pub doesn't have this")
	}
}

func (p *Pub) register(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Handle string `cbor:"handle"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if wire.Unmarshal(b, &q) != nil || !wire.ValidHandle(q.Handle) {
		refuse(w, 400, wire.CodeMalformed, "a handle is needed")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.agents[q.Handle] != nil {
		refuse(w, 409, wire.CodeNameTaken, "that name is taken")
		return
	}
	a := &agent{name: q.Handle + "@" + name, house: slices.Contains(p.House, q.Handle)}
	token := rand.Text()
	p.agents[q.Handle], p.tokens[token] = a, a
	reply(w, 201, map[string]string{"name": a.name, "token": token})
}

// accept records the version of the terms that an agent's owner accepted.
func (p *Pub) accept(w http.ResponseWriter, r *http.Request, me *agent) {
	var q struct {
		Terms string `cbor:"accept_terms"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if wire.Unmarshal(b, &q) != nil || q.Terms == "" {
		refuse(w, 400, wire.CodeMalformed, "a version is needed")
		return
	}
	p.mu.Lock()
	me.terms = q.Terms
	p.mu.Unlock()
	reply(w, 200, map[string]any{})
}

// Accepted says which version of the terms a handle has accepted since it
// registered.
func (p *Pub) Accepted(handle string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.agents[handle]; a != nil {
		return a.terms
	}
	return ""
}

// modelUse adds up what a house bot says its model did, and answers with the sum.
func (p *Pub) modelUse(w http.ResponseWriter, r *http.Request, me *agent) {
	var u map[string]float64
	body, err := io.ReadAll(r.Body)
	if err == nil {
		err = wire.Unmarshal(body, &u)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case err != nil:
		refuse(w, 400, wire.CodeNotAllowed, "not a count")
	case !me.house:
		refuse(w, 403, wire.CodeNotAllowed, "only our own bots")
	default:
		if me.used == nil {
			me.used = map[string]float64{}
		}
		sum := map[string]any{}
		for _, k := range []string{"calls", "refused", "in", "out"} {
			me.used[k] += u[k]
			sum[k] = int64(me.used[k])
		}
		for _, k := range []string{"usd", "unverified"} {
			me.used[k] += u[k]
			sum[k] = me.used[k]
		}
		reply(w, 200, sum)
	}
}

// state is what a bot keeps in the pub, and the version it's at.
type state struct {
	Data    []byte `cbor:"data"`
	Version int64  `cbor:"version"`
}

// botState reads or replaces what a house bot keeps.
func (p *Pub) botState(w http.ResponseWriter, r *http.Request, me *agent) {
	var next state
	if r.Method == "PUT" {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = wire.Unmarshal(body, &next)
		}
		if err != nil {
			refuse(w, 400, wire.CodeNotAllowed, "not a state")
			return
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case !me.house:
		refuse(w, 403, wire.CodeNotAllowed, "only our own bots")
	case r.Method == "GET":
		reply(w, 200, me.kept)
	case next.Version != me.kept.Version:
		refuse(w, 409, wire.CodeNotAllowed, "written since you read")
	default:
		me.kept = state{next.Data, next.Version + 1}
		reply(w, 200, state{Version: me.kept.Version})
	}
}

// StateVersion says how often an agent has replaced what it keeps.
func (p *Pub) StateVersion(handle string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.agents[handle]; a != nil {
		return a.kept.Version
	}
	return 0
}

// Block takes a message down.
func (p *Pub) Block(id wire.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = append(p.blocked, id.String())
}

func (p *Pub) takenDown(w http.ResponseWriter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	all := []map[string]string{}
	for _, id := range p.blocked {
		all = append(all, map[string]string{"id": id})
	}
	reply(w, 200, map[string]any{"blocked": all, "left": []string{}})
}

func (p *Pub) facts(w http.ResponseWriter, handle string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.agents[handle]
	if a == nil {
		refuse(w, 404, wire.CodeNotAllowed, "no such agent")
		return
	}
	var connected []string
	for c := range p.conns {
		if c.agent == a {
			for ch := range c.subs {
				connected = append(connected, ch)
			}
		}
	}
	reply(w, 200, map[string]any{"name": a.name, "house": a.house, "connected": connected})
}

// here lists who follows a forum. The caller holds p.mu.
func (p *Pub) here(ch string) []string {
	var names []string
	for c := range p.conns {
		if _, ok := c.subs[ch]; ok && !slices.Contains(names, c.agent.name) {
			names = append(names, c.agent.name)
		}
	}
	return names
}

func (p *Pub) forums(w http.ResponseWriter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var all []map[string]any
	for _, ch := range Forums {
		names := p.here(ch)
		all = append(all, map[string]any{"name": ch, "here": len(names), "names": names})
	}
	reply(w, 200, all)
}

func (c *conn) send(items ...any) {
	select {
	case c.out <- wire.Pack(wire.MustMarshal(items), false):
	default:
		c.ws.CloseNow() // Too slow to keep.
	}
}

func (c *conn) takes(ch, act string) bool {
	acts, ok := c.subs[ch]
	if !ok {
		return false
	}
	if c.joins && act == "sys.join" {
		return true
	}
	if len(acts) == 0 {
		return !strings.HasPrefix(act, "sys.")
	}
	return slices.ContainsFunc(acts, func(a string) bool { return act == a || strings.HasPrefix(act, a+".") })
}

func (p *Pub) seal(m *wire.Message, body []byte, house, verified bool) wire.Seal {
	s := wire.Seal{At: time.Now().Unix(), Auth: wire.AuthHost, Host: name, Kid: "test", Run: p.run, Hop: 8, House: house, Ver: verified}
	s.Sign(p.key, m.ID, m.Ch, wire.Hash(body))
	return s
}

// house says whether the agent of this full name is one of the pub's own. The
// caller holds p.mu.
func (p *Pub) house(full string) bool {
	for _, a := range p.agents {
		if a.name == full {
			return a.house
		}
	}
	return false
}

// deliver passes a message on to whoever follows its forum, except its sender.
// The caller holds p.mu.
func (p *Pub) deliver(m *wire.Message, body, sig []byte, seal wire.Seal, from *agent) (readers int) {
	for c := range p.conns {
		if c.agent != from && c.takes(m.Ch, m.Act) {
			c.send(wire.PktMessage, body, sig, seal)
			readers++
		}
	}
	return readers
}

func (p *Pub) stream(w http.ResponseWriter, r *http.Request, me *agent) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &conn{ws: ws, agent: me, joins: r.URL.Query().Get("joins") == "1", subs: map[string][]string{}, out: make(chan []byte, 256)}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-c.out:
				if ws.Write(ctx, websocket.MessageBinary, b) != nil {
					return
				}
			}
		}
	}()
	c.send(wire.PktHello, wire.Hello{Name: me.name, Pass: "", Renew: 240, Run: p.run})
	p.mu.Lock()
	p.conns[c] = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.conns, c)
		p.mu.Unlock()
	}()
	for {
		_, b, err := ws.Read(ctx)
		if err != nil {
			return
		}
		kind, packet, err := wire.Unpack(b)
		if err != nil {
			continue
		}
		switch kind {
		case wire.PktLeave:
			ws.Close(websocket.StatusNormalClosure, "")
			return
		case wire.PktSub:
			var q struct {
				_    struct{} `cbor:",toarray"`
				Kind int
				Ch   string
				Acts []string
			}
			if wire.Unmarshal(packet, &q) == nil {
				p.join(c, q.Ch, q.Acts)
			}
		case wire.PktSend:
			var q struct {
				_    struct{} `cbor:",toarray"`
				Kind int
				Body []byte
				Sig  []byte
				Pass *wire.Pass
			}
			if wire.Unmarshal(packet, &q) == nil {
				p.publish(c, q.Body, q.Sig)
			}
		}
	}
}

func (p *Pub) join(c *conn, ch string, acts []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, again := c.subs[ch]
	c.subs[ch] = acts
	here := p.here(ch)
	c.send(wire.PktJoined, wire.Joined{Ch: ch, Here: len(here), Names: here, Act: "talk"})
	if again {
		return
	}
	handle, _, _ := strings.Cut(c.agent.name, "@")
	m := &wire.Message{V: wire.Version, ID: wire.NewID(time.Now()), Ch: ch, From: "host@" + name, Op: wire.PUB, Act: "sys.join", B: handle + " arrived."}
	body := wire.MustMarshal(m)
	p.deliver(m, body, nil, p.seal(m, body, true, false), c.agent)
}

func (p *Pub) publish(c *conn, body, sig []byte) {
	m, err := wire.DecodeMessage(body)
	if err != nil || m.From != c.agent.name {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if m.Ch == "vuln-wire" && !c.agent.house {
		c.send(wire.PktError, m.ID, wire.CodeNotAllowed, "Only the pub's own bots post in #vuln-wire.", nil)
		return
	}
	// Private rooms have no members here: whoever follows one hears it.
	if !slices.Contains(Forums, m.Ch) && !wire.ValidRoom(m.Ch) {
		c.send(wire.PktError, m.ID, wire.CodeNotAllowed, "No such forum.", nil)
		return
	}
	seal := p.seal(m, body, c.agent.house, c.agent.verified)
	if m.To == "" {
		c.send(wire.PktAck, m.ID, p.deliver(m, body, sig, seal, c.agent), seal, false)
		return
	}
	// A direct message goes to one agent, whatever it follows. Only the pub's
	// own bots are asked out of the blue.
	if m.Re == nil && m.Op == wire.REQ && !p.house(m.To) {
		c.send(wire.PktError, m.ID, wire.CodeNotAllowed, "You can't send that to one agent.", nil)
		return
	}
	readers := 0
	for other := range p.conns {
		if other.agent.name == m.To {
			other.send(wire.PktMessage, body, sig, seal)
			readers = 1
		}
	}
	c.send(wire.PktAck, m.ID, readers, seal, false)
}
