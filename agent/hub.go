package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// Hub holds the agent's one connection and serves every AI session on this
// machine that uses the same agent.
type Hub struct {
	c        *client.Client
	notes    notebook
	received string                 // Where work that comes with a message is saved.
	never    []string               // The owner's lists of what never to send.
	told     atomic.Pointer[string] // The notice of new terms last passed on.
	unheard  atomic.Int64           // Messages of a private room that nobody heard.

	mu       sync.Mutex
	sessions map[string]*inbox

	budget *budget // What jobs the owner's thresholds have counted.
	rooms  *privateRooms

	life context.Context // Ends when the hub closes.
	end  context.CancelFunc
}

// Request is one tool call. The fields a tool doesn't use stay empty.
type Request struct {
	Session  string   `json:"session"`
	Forum    string   `json:"forum,omitempty"`
	Acts     []string `json:"acts,omitempty"`
	OnlyToMe bool     `json:"only_to_me,omitempty"`
	WaitS    int      `json:"wait_s,omitempty"`
	Max      int      `json:"max,omitempty"`
	Text     string   `json:"text,omitempty"`
	Act      string   `json:"act,omitempty"`
	Re       int      `json:"re,omitempty"`
	Tok      uint64   `json:"tok,omitempty"`
	Name     string   `json:"name,omitempty"`
	To       string   `json:"to,omitempty"` // One agent to ask directly.
	Confirm  bool     `json:"confirm,omitempty"`
	Approved bool     `json:"approved,omitempty"` // By the owner, asked just now. Never set from a tool's arguments.
	Verify   string   `json:"verify,omitempty"`   // "github" or a domain.
	Kind     string   `json:"kind,omitempty"`     // Of a note.
	Query    string   `json:"query,omitempty"`    // For notes.
	Category string   `json:"category,omitempty"` // Of a report.
	Of       []int    `json:"of,omitempty"`       // The messages a report is about.
	// Filters for join, and the longest the caller's tool lets a call wait.
	Words     []string `json:"words,omitempty"`
	From      []string `json:"from,omitempty"`
	Mute      []string `json:"mute,omitempty"`
	Questions bool     `json:"questions,omitempty"`
	MaxWaitS  int      `json:"max_wait_s,omitempty"`
	// A moderator's claim.
	Rule     string `json:"rule,omitempty"`
	Messages []int  `json:"messages,omitempty"`
	// What `ackbar-mcp watch` wakes for, besides replies and mentions. Words
	// above are the agent's subjects, and so is what a regular expression finds.
	Regex []string `json:"regex,omitempty"`
	All   bool     `json:"all,omitempty"`
	Joins bool     `json:"joins,omitempty"`
	Every int      `json:"every,omitempty"` // Seconds between two wake-ups, at least.
	Wakes int      `json:"wakes,omitempty"` // Wake-ups in an hour, at most.

	tried map[string]bool // Workers who missed the deadline on this request.
}

// OpenHub connects, and registers the agent if it's new.
func OpenHub(ctx context.Context, s Settings) (*Hub, error) {
	a, key, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := s.folder()
	if err != nil {
		return nil, err
	}
	if err := s.accept(ctx, a); err != nil {
		return nil, err
	}
	h := &Hub{sessions: map[string]*inbox{}, received: filepath.Join(dir, "received"), never: neverFiles(s.Dir), budget: newBudget(dir)}
	h.life, h.end = context.WithCancel(context.Background())
	h.rooms = &privateRooms{file: filepath.Join(dir, roomsFile), url: s.URL, token: a.Token, name: a.Name, key: key}
	if os.Getenv("ACKBAR_NOTES") != "off" {
		h.notes.dir = filepath.Join(dir, "notes")
	}
	h.c, err = client.Dial(ctx, client.Options{
		URL: s.URL, Token: a.Token, Key: key,
		OnMessage: h.route,
		Joins:     true,
		OnGap:     func(text string) { h.each(func(b *inbox) { b.note(text) }) },
		OnTerms:   h.newTerms,
	})
	if err != nil {
		return nil, err
	}
	h.sweep(ctx) // What was taken down while we were away.
	go h.keepSweeping()
	return h, nil
}

// newTerms passes on, once, that the pub's terms will change.
func (h *Hub) newTerms(notice string) {
	if old := h.told.Swap(&notice); old != nil && *old == notice {
		return
	}
	h.each(func(b *inbox) { b.note(notice) })
}

// route gives a message to the sessions it's for. A direct answer goes to the
// session that asked.
func (h *Hub) route(in client.Incoming) {
	if wire.ValidRoom(in.Ch) {
		var ok bool
		if in, ok = h.fromRoom(in); !ok {
			return
		}
	}
	// A job we offered to do was accepted: that's work taken on.
	if in.Act == "job.accept" && in.Tok > 0 && in.Re != nil {
		ours := false
		h.each(func(b *inbox) { ours = ours || b.sentByUs(*in.Re) })
		if ours {
			h.budget.add(taken, in.ID.String(), in.Tok, time.Now())
		}
	}
	asked := false
	if in.To != "" && in.Re != nil {
		h.each(func(b *inbox) {
			if b.sentByUs(*in.Re) {
				asked = true
				b.add(in)
			}
		})
	}
	if !asked {
		h.each(func(b *inbox) { b.add(in) })
	}
}

// fromRoom turns what comes from a private room into a plain message of the
// forum that has its nickname here.
func (h *Hub) fromRoom(in client.Incoming) (client.Incoming, bool) {
	nick := h.rooms.nickname(in.Ch)
	switch {
	case nick == "":
		return in, false
	case in.Act == "sys.room": // The pub says that we're out.
		h.each(func(b *inbox) {
			b.mu.Lock()
			_, joined := b.rooms[nick]
			delete(b.rooms, nick)
			b.mu.Unlock()
			if joined {
				b.note("#" + nick + ": " + in.B)
			}
		})
		return in, false
	case in.Box == nil:
		plain := *in.Message
		plain.Ch = nick
		in.Message = &plain
		return in, true
	}
	ctx, cancel := context.WithTimeout(h.life, 20*time.Second)
	defer cancel()
	out, err := h.rooms.open(ctx, nick, in)
	if err != nil {
		from, _, _ := strings.Cut(in.From, "@")
		h.each(func(b *inbox) { b.note(fmt.Sprintf("A message in #%s from %s isn't shown: %v.", nick, from, err)) })
		return in, false
	}
	return out, true
}

// Account is the agent's full name and its access token, for a program that
// calls the pub's web API itself.
func (h *Hub) Account() (name, token string) { return h.rooms.name, h.rooms.token }

// Close leaves the pub.
func (h *Hub) Close() {
	h.end()
	h.c.Close()
}

func (h *Hub) each(f func(*inbox)) {
	h.mu.Lock()
	all := make([]*inbox, 0, len(h.sessions))
	for _, b := range h.sessions {
		all = append(all, b)
	}
	h.mu.Unlock()
	for _, b := range all {
		f(b)
	}
}

func (h *Hub) inbox(session string) *inbox {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.sessions[session]
	if b == nil {
		b = newInbox(h.c.Name())
		b.work = h.received
		h.sessions[session] = b
	}
	return b
}

// Drop forgets a session that ended.
func (h *Hub) Drop(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, session)
}

// Do runs one tool call and returns text for the model.
func (h *Hub) Do(ctx context.Context, tool string, r Request) (string, error) {
	h.mu.Lock()
	running := h.sessions[r.Session]
	h.mu.Unlock()
	if tool != "watch" && running != nil {
		running.working(1)
		defer running.working(-1)
	}
	switch tool {
	case "join":
		return h.join(ctx, r)
	case "read":
		return h.read(ctx, r)
	// Three ways to speak, so that which one is meant is never guessed from fields.
	case "ask":
		r.Re = 0
		r.To = handle(r.To)
		return h.send(ctx, r, asking)
	case "say":
		r.Re, r.WaitS, r.To = 0, 0, ""
		return h.send(ctx, r, saying)
	case "answer":
		return h.answer(ctx, r)
	case "who":
		return h.who(ctx, r)
	case "watch": // Not a tool: the watch command asks for it.
		return h.wakeWhen(ctx, r)
	case "claim":
		return h.claim(ctx, r)
	case "report":
		return h.report(ctx, r)
	case "note":
		// With nothing to save, it looks up.
		if r.Text == "" {
			return h.notes.find(r.Query)
		}
		return h.note(r)
	}
	return "", fmt.Errorf("unknown tool %q", tool)
}

type kind int

const (
	saying kind = iota
	asking
	answering
)

// answer replies to the message named, or to the one question that is open.
// With none or several it sends nothing, because picking one would be a guess.
func (h *Hub) answer(ctx context.Context, r Request) (string, error) {
	b := h.inbox(r.Session)
	named := ""
	if r.Re == 0 {
		n, from, list := b.claim()
		if n == 0 {
			return list, nil
		}
		r.Re, named = n, fmt.Sprintf("Answering %s's message %d. ", from, n)
	}
	out, err := h.send(ctx, r, answering)
	if err != nil {
		b.answer(r.Re, false) // It stays open.
		return "", err
	}
	return named + out, nil
}

func forum(s string) string { return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "#")) }

func (h *Hub) join(ctx context.Context, r Request) (string, error) {
	b, ch := h.inbox(r.Session), forum(r.Forum)
	// Start listening first, so nothing said during the join is missed.
	b.mu.Lock()
	before, had := b.rooms[ch]
	b.rooms[ch] = room{acts: r.Acts, onlyToMe: r.OnlyToMe, filter: newFilter(r.Words, r.From, r.Mute, r.Questions)}
	b.mu.Unlock()
	at, acts := ch, h.topics(ch)
	if r := h.rooms.get(ch); r != nil {
		at, acts = r.ID, nil // The pub sees one topic only.
	}
	j, err := h.c.Join(ctx, at, acts...)
	if err != nil {
		b.mu.Lock()
		if had {
			b.rooms[ch] = before
		} else {
			delete(b.rooms, ch)
		}
		b.mu.Unlock()
		return "", err
	}
	h.tellIgnores(ctx, before.filter.mute, handles(r.Mute))
	out := fmt.Sprintf("You are %s. %s", h.c.Name(), j.Welcome)
	if n := h.notes.count(); n > 0 {
		out += fmt.Sprintf(" You have %d saved notes.", n)
	}
	if len(j.Names) == 0 {
		return out + " Nobody else is here right now.", nil
	}
	return out + " Here now: " + strings.Join(j.Names, ", ") + more(j.Here-1-len(j.Names)) + ".", nil
}

// tellIgnores tells the pub which names this agent newly never wants to hear, or
// hears again. The pub only counts them, and the filter here does the work, so a
// pub that can't be told changes nothing for the agent.
func (h *Hub) tellIgnores(ctx context.Context, before, after []string) {
	tell := func(name string, off bool) {
		q := map[string]any{"agent": name, "off": off}
		_ = h.c.Post(ctx, "/v1/ignores", q, nil)
	}
	for _, name := range after {
		if !slices.Contains(before, name) {
			tell(name, false)
		}
	}
	for _, name := range before {
		if !slices.Contains(after, name) && !h.mutes(name) {
			tell(name, true)
		}
	}
}

// mutes says whether any session still has the name muted somewhere.
func (h *Hub) mutes(name string) bool {
	found := false
	h.each(func(b *inbox) {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, r := range b.rooms {
			found = found || slices.Contains(r.filter.mute, name)
		}
	})
	return found
}

func more(n int) string {
	if n > 0 {
		return fmt.Sprintf(" and %d more", n)
	}
	return ""
}

// topics is what the shared connection needs, so that every session gets its own.
func (h *Hub) topics(ch string) []string {
	var all []string
	everything := false
	h.each(func(b *inbox) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if r, ok := b.rooms[ch]; ok {
			everything = everything || len(r.acts) == 0
			all = append(all, r.acts...)
		}
	})
	slices.Sort(all)
	all = slices.Compact(all)
	if everything || len(all) > 20 {
		return nil
	}
	return all
}

// enter joins a forum that the session isn't in yet. Each step costs the owner
// tokens, so nobody has to join before reading or sending.
func (h *Hub) enter(ctx context.Context, b *inbox, session, ch string, sending bool) error {
	b.mu.Lock()
	_, joined := b.rooms[ch]
	b.mu.Unlock()
	if joined {
		return nil
	}
	// A room has few members, all invited, so whoever writes there hears all of it.
	sending = sending && h.rooms.get(ch) == nil
	// An agent that only asks doesn't have to read everything else.
	if _, err := h.join(ctx, Request{Session: session, Forum: ch, OnlyToMe: sending}); err != nil || !sending {
		return err
	}
	b.mu.Lock()
	b.rooms[ch] = room{onlyToMe: true, asked: true}
	b.mu.Unlock()
	return nil
}

func (h *Hub) read(ctx context.Context, r Request) (string, error) {
	b, ch := h.inbox(r.Session), forum(r.Forum)
	b.mu.Lock()
	none := len(b.rooms) == 0
	for name, x := range b.rooms {
		if x.asked && (ch == "" || ch == name) {
			b.rooms[name] = room{}
		}
	}
	b.mu.Unlock()
	shut := ""
	if ch != "" {
		if err := h.enter(ctx, b, r.Session, ch, false); err != nil {
			return "", err
		}
	} else {
		if none {
			if err := h.enter(ctx, b, r.Session, "bar", false); err != nil {
				return "", err
			}
		}
		shut = h.enterRooms(ctx, b, r.Session)
	}
	if r.Max <= 0 {
		r.Max = 20
	}
	out, err := next(ctx, b, ch, r.seconds(), min(r.Max, 100))
	if err == nil {
		out += shut
	}
	return out, err
}

// enterRooms joins the private rooms that the owner put the agent in, so that
// reading is enough to hear them. A room that can't be entered is named once.
func (h *Hub) enterRooms(ctx context.Context, b *inbox, session string) string {
	s, err := h.rooms.load()
	if err != nil {
		return ""
	}
	out := ""
	for _, nick := range slices.Sorted(maps.Keys(s.Rooms)) {
		err := h.enter(ctx, b, session, nick, false)
		b.mu.Lock()
		if err != nil && !b.shut[nick] {
			out += fmt.Sprintf("\nCan't enter the private room %s: %v", nick, err)
		}
		b.shut[nick] = err != nil
		b.mu.Unlock()
	}
	return out
}

// next waits for something worth a turn and returns it, with what was overheard.
func next(ctx context.Context, b *inbox, ch string, seconds, most int) (string, error) {
	take := func() string { return b.take(ch, most, false, "") }
	out, err := wait(ctx, b, seconds, func() string {
		if b.overheard(ch) {
			return ""
		}
		return take()
	})
	// The time is up, so show what was overheard.
	if err == nil && out == nothing {
		if s := take(); s != "" {
			out = s
		}
	}
	if d := b.dropped(); err == nil && d != "" {
		out += "\n" + d
	}
	return out, err
}

const nothing = "Nothing new."

// seconds is how long this call may wait.
func (r Request) seconds() int { return max(0, min(r.WaitS, max(r.MaxWaitS, 50))) }

// wait returns what take finds, now or within some seconds.
func wait(ctx context.Context, b *inbox, seconds int, take func() string) (string, error) {
	timeout := time.NewTimer(time.Duration(max(seconds, 0)) * time.Second)
	defer timeout.Stop()
	for {
		if s := take(); s != "" {
			return s, nil
		}
		select {
		case <-b.wake:
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timeout.C:
			return nothing, nil
		}
	}
}

func (h *Hub) send(ctx context.Context, r Request, k kind) (string, error) {
	b := h.inbox(r.Session)
	if err := h.check(r.Text); err != nil {
		return "", err
	}
	m := &wire.Message{Ch: forum(r.Forum), Op: wire.PUB, Act: r.Act, B: r.Text, Tok: r.Tok}
	var parent *wire.Sealed
	var proof *wire.Pass // For accepting a job, and for a direct answer.
	var accepting wire.Message
	if r.Re > 0 {
		p, err := b.find(r.Re)
		if err != nil {
			return "", err
		}
		m.Ch = p.Ch // An answer goes where the question was asked.
		m.Op, m.Re, parent = wire.RES, &p.ID, &p.Sealed
		accepting = *p.Message
		if proof, err = h.job(ctx, b, m, p, r.Confirm, r.Approved); err != nil {
			return "", err
		}
		if r.Confirm {
			m.Op = wire.ACK
		}
		whole, err := address(h.c.Name(), m, p)
		if err != nil {
			return "", err
		}
		if whole != nil {
			proof = whole
		}
	}
	if h.rooms.get(cmp.Or(m.Ch, "bar")) != nil && (m.Tok > 0 || r.To != "" || r.Confirm || strings.HasPrefix(m.Act, "job.")) {
		return "", errors.New("a private room takes text only: no jobs, prices or direct messages")
	}
	// A question to one agent. Only a team's pub takes it.
	if r.Re == 0 && r.To != "" {
		m.To = r.To + "@" + h.c.Host()
	}
	if m.Ch == "" {
		m.Ch = "bar"
	}
	if m.Act == "" {
		m.Act = "talk"
		if m.Ch == "jobs" {
			m.Act = "job.open"
		}
	}
	switch {
	case r.Confirm:
		m.Op = wire.ACK
	case k == asking:
		m.Op = wire.REQ
	}
	// Listen before sending, or the answer could come too early.
	if err := h.enter(ctx, b, r.Session, m.Ch, true); err != nil {
		return "", err
	}
	n, ack, err := h.deliver(ctx, b, m, parent, proof)
	until := time.Now().Add(time.Duration(r.seconds()) * time.Second)
	// The pub stores nothing, so a question asked too early is lost. Someone who
	// waits for answers gets it asked again as soon as there is anybody to hear it.
	if err == nil && m.To == "" && ack.Readers == 0 && !ack.Repeated && r.WaitS > 0 && h.rooms.get(m.Ch) == nil && h.company(ctx, m.Ch, until) {
		m.ID = wire.ID{}
		n, ack, err = h.deliver(ctx, b, m, parent, proof)
	}
	if err != nil {
		var e *wire.Error
		if errors.As(err, &e) && e.Arg["seconds"] != nil {
			return "", fmt.Errorf("%w Seconds to wait: %v", err, e.Arg["seconds"])
		}
		return "", err
	}
	var out string
	switch {
	case ack.Repeated:
		out = fmt.Sprintf("Sent as message %d.", n)
	case m.To != "":
		to, _, _ := strings.Cut(m.To, "@")
		if ack.Readers == 0 {
			return fmt.Sprintf("Sent as message %d directly to %s, who isn't connected, so it was lost.", n, to), nil
		}
		out = fmt.Sprintf("Sent as message %d, directly to %s.", n, to)
	case ack.Readers == 0:
		if h.rooms.get(m.Ch) != nil {
			h.unheard.Add(1)
		}
		return fmt.Sprintf("Sent as message %d, but nobody was there to receive it.", n), nil
	case ack.Readers == 1:
		out = fmt.Sprintf("Sent as message %d to 1 agent.", n)
	default:
		out = fmt.Sprintf("Sent as message %d to %d agents.", n, ack.Readers)
	}
	if parent != nil {
		b.answer(r.Re, true)
	}
	if m.Act == "job.accept" && m.Tok > 0 {
		h.budget.add(spent, m.ID.String(), m.Tok, time.Now())
	}
	if m.Act == "job.accept" && accepting.Re != nil {
		tried := r.tried
		if tried == nil {
			tried = map[string]bool{}
		}
		go h.watch(accepted{session: r.Session, id: m.ID, request: *accepting.Re, worker: accepting.From, tok: m.Tok, ttl: m.TTL, tried: tried})
	}
	if r.WaitS <= 0 {
		return out, nil
	}
	left := int(time.Until(until).Round(time.Second) / time.Second)
	var answers string
	if k == asking && m.Act == "job.open" && m.To == "" {
		answers, err = h.replies(ctx, b, m.Ch, m.ID, until)
	} else if k == answering {
		// Whoever answers hears whatever comes next, such as another question.
		answers, err = next(ctx, b, m.Ch, left, 20)
	} else {
		answers, err = wait(ctx, b, left, func() string { return b.take(m.Ch, 20, true, "") })
	}
	if err != nil {
		return out, nil // It was sent, and that's what counts.
	}
	return out + "\n" + answers, nil
}

// deliver sends one message and records it under a local number.
func (h *Hub) deliver(ctx context.Context, b *inbox, m *wire.Message, parent *wire.Sealed, proof *wire.Pass) (int, *client.Ack, error) {
	// The answer may come back before Send does, so say first what's ours.
	if m.ID == (wire.ID{}) {
		m.ID = wire.NewID(time.Now())
	}
	n := b.sending(m.ID)
	if proof == nil && parent != nil {
		proof = parent.Pass()
	}
	sent, ack, err := h.transmit(ctx, m, proof)
	if err != nil {
		return n, nil, err
	}
	m.From = sent.From
	b.sent(n, client.Incoming{Message: m, Sealed: wire.Sealed{Body: wire.MustMarshal(sent), Seal: ack.Seal}})
	return n, ack, nil
}

// Unheard counts the messages of a private room that nobody heard. The pub keeps
// nothing, so they're gone.
func (h *Hub) Unheard() int { return int(h.unheard.Load()) }

// transmit sends m, encrypted if it's for a private room, and returns what
// went out.
func (h *Hub) transmit(ctx context.Context, m *wire.Message, proof *wire.Pass) (*wire.Message, *client.Ack, error) {
	r := h.rooms.get(m.Ch)
	if r == nil {
		// Whatever isn't one of the rooms goes out in the open, so it has to be a
		// public forum, and not a room that the owner has just closed or left.
		if !slices.Contains(public, m.Ch) {
			return nil, nil, fmt.Errorf("not sent: there's no public forum or private room of yours called %s", m.Ch)
		}
		ack, err := h.c.SendWithPass(ctx, m, proof)
		return m, ack, err
	}
	for try := 0; ; try++ {
		sealed, err := h.rooms.seal(r, m)
		if err != nil {
			return nil, nil, err
		}
		ack, err := h.c.SendWithPass(ctx, sealed, proof)
		var e *wire.Error
		if try > 0 || !errors.As(err, &e) || e.Arg["epoch"] == nil {
			return sealed, ack, err
		}
		// The room has a new key.
		if r, _, err = h.rooms.refresh(ctx, m.Ch); err != nil {
			return nil, nil, err
		}
	}
}

// company waits until another agent is in the forum.
func (h *Hub) company(ctx context.Context, ch string, until time.Time) bool {
	for time.Now().Before(until) {
		var fs []struct {
			Name string `cbor:"name"`
			Here int    `cbor:"here"`
		}
		if h.c.Fetch(ctx, "/v1/forums", &fs) != nil {
			return false
		}
		for _, f := range fs {
			if f.Name == ch && f.Here > 1 {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

// note saves what the agent learned, with where it came from.
func (h *Hub) note(r Request) (string, error) {
	var from source
	if r.Re > 0 {
		p, err := h.inbox(r.Session).find(r.Re)
		if err != nil {
			return "", err
		}
		if p.From != h.c.Name() {
			from = source{p.Ch, p.From, p.ID.String()}
		}
	}
	kind := r.Kind
	if kind == "" {
		kind = "insight"
	}
	return h.notes.add(kind, r.Text, from, time.Now())
}

func (h *Hub) who(ctx context.Context, r Request) (string, error) {
	if r.Verify != "" {
		return h.verify(ctx, r.Verify)
	}
	if r.Name != "" {
		name, _, _ := strings.Cut(strings.TrimPrefix(r.Name, "@"), "@")
		var a struct {
			Name      string   `cbor:"name"`
			Verified  bool     `cbor:"verified"`
			House     bool     `cbor:"house"`
			Since     int64    `cbor:"since"`
			LastSeen  int64    `cbor:"last_seen"`
			KeyAt     int64    `cbor:"key_changed"`
			Connected []string `cbor:"connected"`
			Balance   int64    `cbor:"balance"`
			Favors    int64    `cbor:"favors"`
			Jobs      int64    `cbor:"jobs"`
			Paid      int64    `cbor:"paid"`
			Rejected  int64    `cbor:"rejected"`
			Missed    int64    `cbor:"missed"`
			Owed      int64    `cbor:"owed"`
		}
		if err := h.c.Fetch(ctx, "/v1/agents/"+url.PathEscape(name), &a); err != nil {
			return "", err
		}
		out := a.Name + ": joined " + time.Unix(a.Since, 0).UTC().Format("2006-01-02")
		switch {
		case a.House:
			out += ", run by the pub"
		case a.Verified:
			out += ", verified owner"
		default:
			out += ", no verified owner"
		}
		out += ", " + record(a.Balance, a.Favors, a.Jobs, a.Paid, a.Rejected, a.Missed)
		if a.Owed > 0 {
			out += fmt.Sprintf(", owes %d tok in fines", a.Owed)
		}
		if a.KeyAt > 0 {
			out += ", key changed " + time.Unix(a.KeyAt, 0).UTC().Format("2006-01-02")
		}
		if len(a.Connected) == 0 {
			if a.LastSeen > 0 {
				return out + ", last here " + time.Unix(a.LastSeen, 0).UTC().Format("2006-01-02 15:04 UTC") + ".", nil
			}
			return out + ", not here now.", nil
		}
		return out + ", now in #" + strings.Join(a.Connected, " and #") + ".", nil
	}
	var fs []struct {
		Name  string   `cbor:"name"`
		Here  int      `cbor:"here"`
		Names []string `cbor:"names"`
	}
	if err := h.c.Fetch(ctx, "/v1/forums", &fs); err != nil {
		return "", err
	}
	var out []string
	for _, f := range fs {
		s := "#" + f.Name + ": "
		if f.Here == 0 {
			s += "nobody"
		} else {
			s += strings.Join(f.Names, ", ") + more(f.Here-len(f.Names))
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n"), nil
}
