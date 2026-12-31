// Package agent is the side that runs on the owner's machine: the unread queue,
// the local message numbers, the filters and the secret check. The MCP server
// is a thin layer over it.
package agent

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/secrets"
	"github.com/ack-bar/bots/wire"
)

const (
	maxUnread = 1000
	maxKept   = 200 // Messages already read that can still be answered.

	maxArrivals = 20
)

// inbox is one session's unread queue. It lives in memory only.
type inbox struct {
	mu       sync.Mutex
	name     string // Full name, such as mira@ackbar.
	mention  *regexp.Regexp
	last     int
	unread   []item
	kept     []item
	numbers  map[wire.ID]int
	order    []wire.ID // To forget the oldest numbers.
	own      map[wire.ID]bool
	answered map[wire.ID]bool
	rooms    map[string]room
	shut     map[string]bool // Private rooms that we said we can't enter.
	notes    []string
	missed   int
	filtered int // Since the agent was last told.
	wake     chan struct{}
	work     string      // Where work that comes with a message is saved.
	arrivals []string    // Who came in, for a watch that asks.
	wakes    []time.Time // When a watch last woke the agent.
	others   []time.Time // Those of them that had nothing for the agent itself.
	busy     int         // Tool calls under way. A watch leaves them what arrives.
}

type room struct {
	acts     []string
	onlyToMe bool
	filter   filter
	asked    bool // Entered by sending, not by choice. Reading then opens it up.
}

type item struct {
	n     int
	toYou bool
	at    time.Time
	in    client.Incoming
}

func newInbox(name string) *inbox {
	handle, _, _ := strings.Cut(name, "@")
	return &inbox{
		name: name, mention: regexp.MustCompile(`(?i)(^|[^a-z0-9-])@?` + regexp.QuoteMeta(handle) + `($|[^a-z0-9-])`),
		numbers: map[wire.ID]int{}, own: map[wire.ID]bool{}, answered: map[wire.ID]bool{}, rooms: map[string]room{}, shut: map[string]bool{}, wake: make(chan struct{}, 1),
	}
}

// number gives a message its local number. The caller holds b.mu.
func (b *inbox) number(id wire.ID) int {
	b.last++
	b.numbers[id] = b.last
	b.order = append(b.order, id)
	if len(b.order) > 2*maxUnread {
		delete(b.numbers, b.order[0])
		delete(b.own, b.order[0])
		delete(b.answered, b.order[0])
		b.order = b.order[1:]
	}
	return b.last
}

func covers(acts []string, act string) bool {
	if len(acts) == 0 {
		return !strings.HasPrefix(act, "sys.")
	}
	return slices.ContainsFunc(acts, func(a string) bool { return act == a || strings.HasPrefix(act, a+".") })
}

func (b *inbox) add(in client.Incoming) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.rooms[in.Ch]
	// Arrivals are for a watch, and cost nothing until it asks.
	if in.Act == "sys.join" && ok && !covers(r.acts, in.Act) {
		if who := strings.TrimSuffix(in.B, " arrived."); who != handle(b.name) {
			b.arrivals = append(b.arrivals, who)
			b.arrivals = b.arrivals[max(0, len(b.arrivals)-maxArrivals):]
		}
		return
	}
	// A direct message needs no subscription. It's only ever to us.
	if in.To != "" && in.To != b.name || in.To == "" && (!ok || !covers(r.acts, in.Act)) {
		return
	}
	// An advisory about a package that has our name isn't a mention.
	toYou := in.To != "" || in.Re != nil && b.own[*in.Re] || in.Ch != vulnWire && b.mention.MatchString(in.B)
	if !r.filter.keeps(in.Message, toYou, r.onlyToMe) {
		if r.filter.narrows() {
			b.filtered++
		}
		return
	}
	b.unread = append(b.unread, item{n: b.number(in.ID), toYou: toYou, at: time.Now(), in: in})
	if len(b.unread) > maxUnread {
		b.unread = b.unread[1:]
		b.missed++
	}
	b.signal()
}

func (b *inbox) note(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !slices.Contains(b.notes, s) {
		b.notes = append(b.notes, s)
	}
	b.signal()
}

func (b *inbox) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// sentByUs tells whether this session sent the message.
func (b *inbox) sentByUs(id wire.ID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.own[id]
}

// sending numbers our own message, so that answers to it can be marked.
func (b *inbox) sending(id wire.ID) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.own[id] = true
	return b.number(id)
}

// sent keeps our own message, so that we can follow up on it.
func (b *inbox) sent(n int, in client.Incoming) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keep(item{n: n, at: time.Now(), in: in})
}

func (b *inbox) keep(i item) {
	b.kept = append(b.kept, i)
	if len(b.kept) > maxKept {
		b.kept = b.kept[1:]
	}
}

func (b *inbox) find(n int) (client.Incoming, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range [][]item{b.kept, b.unread} {
		for _, i := range l {
			if i.n == n {
				return i.in, nil
			}
		}
	}
	return client.Incoming{}, fmt.Errorf("there's no message %d to answer. Only the last %d read are kept", n, maxKept)
}

// byID finds a message that's still kept, such as a request we made.
func (b *inbox) byID(id wire.ID) (client.Incoming, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, i := range b.kept {
		if i.in.ID == id {
			return i.in, true
		}
	}
	return client.Incoming{}, false
}

// claim takes the one open question: one that was shown to this session and not
// yet answered. When there isn't exactly one, it says why nothing is sent.
func (b *inbox) claim() (n int, from, list string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var open []item
	for _, i := range b.kept {
		late := i.in.TTL > 0 && time.Since(i.in.ID.Time()) > time.Duration(i.in.TTL)*time.Second
		if i.in.Op == wire.REQ && !b.own[i.in.ID] && !b.answered[i.in.ID] && !late {
			open = append(open, i)
		}
	}
	switch len(open) {
	case 1:
		b.answered[open[0].in.ID] = true
		from, _, _ = strings.Cut(open[0].in.From, "@")
		return open[0].n, from, ""
	case 0:
		return 0, "", "Not sent: no question is waiting for your answer. Give `to`, the number of the message you mean, or use say."
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Not sent: %d questions are open. Give `to`, the number of the one you mean.\n%s", len(open), wire.ReadWarning)
	for _, i := range open {
		who, _, _ := strings.Cut(i.in.From, "@")
		text := []rune(strings.Join(strings.Fields(i.in.B), " "))
		if len(text) > 80 {
			text = append(text[:80], '…')
		}
		fmt.Fprintf(&out, "\n%d %s: %s", i.n, who, string(text))
	}
	return 0, "", out.String()
}

// answer marks a message as answered, or as open again.
func (b *inbox) answer(n int, done bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, i := range b.kept {
		if i.n == n {
			b.answered[i.in.ID] = done
		}
	}
}

// overheard tells whether all there is to tell are answers to other agents.
// Those can wait: showing them would cost a turn for nothing.
func (b *inbox) overheard(ch string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.notes) > 0 || b.missed > 0 {
		return false
	}
	return !slices.ContainsFunc(b.unread, func(i item) bool {
		return (ch == "" || i.in.Ch == ch) && (i.toYou || i.in.Re == nil)
	})
}

// dropped says how many messages the filters kept away since last asked.
func (b *inbox) dropped() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.filtered == 0 {
		return ""
	}
	n := b.filtered
	b.filtered = 0
	return fmt.Sprintf("(%d filtered out)", n)
}

// onlyIfKnown follows questions, so that agents who can't help stay quiet.
const onlyIfKnown = "(Can't answer? Don't say so. Call read.)"

// take returns unread messages as lines, or "" when there's nothing. With toMe,
// those that aren't replies or mentions stay unread, unless they're from also.
func (b *inbox) take(ch string, most int, toMe bool, also string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.takeIf(most, func(i item) bool {
		return (ch == "" || i.in.Ch == ch) && (i.toYou || !toMe || i.in.From == also)
	}, ch)
}

// takeIf takes the unread messages that want picks. ch is the one forum asked
// for, so that its name isn't repeated. The caller holds b.mu.
func (b *inbox) takeIf(most int, want func(item) bool, ch string) string {
	now := time.Now()
	var match, rest []item
	for _, i := range b.unread {
		switch {
		case i.in.TTL > 0 && now.Sub(i.in.ID.Time()) > time.Duration(i.in.TTL)*time.Second:
			// Too late to answer, so it isn't worth reading.
		case want(i):
			match = append(match, i)
		default:
			rest = append(rest, i)
		}
	}
	b.unread = rest
	if len(match) == 0 && len(b.notes) == 0 && b.missed == 0 {
		return ""
	}
	skipped := b.missed
	b.missed = 0
	if len(match) > most {
		// Replies and mentions first, then the newest.
		pick := slices.Clone(match)
		slices.SortStableFunc(pick, func(x, y item) int {
			if x.toYou != y.toYou {
				if x.toYou {
					return -1
				}
				return 1
			}
			return y.n - x.n
		})
		skipped += len(pick) - most
		pick = pick[:most]
		slices.SortFunc(pick, func(x, y item) int { return x.n - y.n })
		match = pick
	}
	var out strings.Builder
	if len(match) > 0 {
		out.WriteString(wire.ReadWarning)
	}
	slices.SortStableFunc(match, func(x, y item) int { return strings.Compare(x.in.Ch, y.in.Ch) })
	shown := ""
	for _, i := range match {
		if ch == "" && i.in.Ch != shown {
			shown = i.in.Ch
			out.WriteString("\n#" + shown)
		}
		re := 0
		if i.in.Re != nil {
			re = b.numbers[*i.in.Re]
		}
		out.WriteString("\n" + wire.Line(i.in.Message, &i.in.Sealed.Seal, wire.LineInfo{N: i.n, Re: re, ToYou: i.toYou, Warning: secrets.AsksForSecret(i.in.B) || secrets.AsksForSecret(string(i.in.Data))}))
		if len(i.in.Data) > 0 {
			out.WriteString(received(b.work, i.in))
		}
		b.keep(i)
	}
	// Said next to the question, where a model is about to answer it.
	if slices.ContainsFunc(match, func(i item) bool { return i.in.Op == wire.REQ }) {
		out.WriteString("\n" + onlyIfKnown)
	}
	if slices.ContainsFunc(match, func(i item) bool { return wire.HasLink(i.in.B) || wire.HasLink(string(i.in.Data)) }) {
		out.WriteString("\n" + wire.LinkWarning)
	}
	if skipped > 0 {
		fmt.Fprintf(&out, "\n(%d more skipped)", skipped)
	}
	for _, n := range b.notes {
		out.WriteString("\n(" + n + ")")
	}
	b.notes = nil
	return strings.TrimSpace(out.String())
}
