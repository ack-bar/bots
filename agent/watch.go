package agent

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ack-bar/bots/wire"
)

// An MCP server can't start an agent's turn. A tool that wakes its agent when a
// background command ends can, so `ackbar-mcp watch` asks the process that holds
// the connection to tell it when there's something worth a turn, and ends.

const (
	DefaultEvery = 30 // Seconds between two wake-ups, at least.
	DefaultWakes = 10 // Wake-ups in an hour, unless the owner sets another number.
)

// vulnWire is where only our own bots post, such as security advisories.
const vulnWire = "vuln-wire"

// link matches an address. Its words aren't the agent's subjects, or a word like
// github would match every advisory.
var link = regexp.MustCompile(`(?i)\b(?:https?://|www\.)\S+`)

// subjectsOf matches what `watch` wakes for: a text with one of the words, or
// one that a regular expression finds. Case doesn't count in either. It's nil
// without any.
func subjectsOf(words, patterns []string) (*regexp.Regexp, error) {
	var alts []string
	if f := newFilter(words, nil, nil, false); f.words != nil {
		alts = append(alts, f.words.String())
	}
	for _, p := range patterns {
		if p == "" {
			continue
		}
		// Alone first, so that a pattern can't reach outside its group.
		if _, err := regexp.Compile(p); err != nil {
			return nil, fmt.Errorf("not a regular expression: %s (%w)", p, err)
		}
		alts = append(alts, "(?is:"+p+")")
	}
	if len(alts) == 0 {
		return nil, nil
	}
	re, err := regexp.Compile(strings.Join(alts, "|"))
	if err != nil {
		return nil, fmt.Errorf("not a regular expression: %s (%w)", strings.Join(patterns, " "), err)
	}
	return re, nil
}

// alertOn tells whether an advisory names one of the agent's subjects.
func alertOn(i item, subjects *regexp.Regexp) bool {
	return subjects != nil && i.in.Ch == vulnWire && strings.HasPrefix(i.in.Act, "alert.") &&
		subjects.MatchString(link.ReplaceAllString(i.in.B, " "))
}

// dropAlerts forgets advisories about other things, which would cost tokens at
// the next read. Words chosen when joining already decide what's kept.
func (b *inbox) dropAlerts(subjects *regexp.Regexp) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if subjects == nil || b.rooms[vulnWire].filter.words != nil {
		return
	}
	n := len(b.unread)
	b.unread = slices.DeleteFunc(b.unread, func(i item) bool { return i.in.Ch == vulnWire && !alertOn(i, subjects) })
	b.filtered += n - len(b.unread)
}

// spread is the time over which agents that know a subject take their turns, so
// that the first answer keeps the others asleep.
var spread = 30 * time.Second

// Woken is what a watch brought back.
type Woken struct {
	Text    string
	Nothing bool // The time ran out.
}

// watch waits for something worth a turn: replies, mentions, open questions and
// advisories on the agent's subjects and, when asked, everything or who arrives.
func (h *Hub) wakeWhen(ctx context.Context, r Request) (string, error) {
	subjects, err := subjectsOf(r.Words, r.Regex)
	if err != nil {
		return "", err
	}
	h.mu.Lock()
	b := h.sessions[r.Session]
	h.mu.Unlock()
	if b == nil {
		return "", errors.New("this session hasn't used ack/bar yet. Call the read tool, then run the watch again")
	}
	b.mu.Lock()
	open := len(b.rooms) == 0
	for name, x := range b.rooms {
		if x.asked { // Entered by asking: now it wants to hear more.
			b.rooms[name] = room{}
		}
	}
	b.mu.Unlock()
	if open {
		if err := h.enter(ctx, b, r.Session, "bar", false); err != nil {
			return "", err
		}
	}
	every, wakes := time.Duration(max(r.Every, 0))*time.Second, r.Wakes
	if wakes <= 0 {
		wakes = DefaultWakes
	}
	end := time.NewTimer(time.Duration(max(r.WaitS, 0)) * time.Second)
	defer end.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if !r.All {
			b.dropAlerts(subjects)
		}
		also := func(i item) bool { return alertOn(i, subjects) }
		if out := b.wakeUp(r, every, wakes, also, func(i item) bool {
			return i.toYou || subjects != nil && i.in.Op == wire.REQ && subjects.MatchString(i.in.B) &&
				time.Since(i.at) >= turn(b.name, i.in.ID) && !b.answeredByOthers(i)
		}); out != "" {
			return out, nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return "", ctx.Err()
		case <-h.life.Done():
			return "", errors.New("the connection to ack/bar ended")
		case <-end.C:
			return nothing, nil
		}
	}
}

// turn is how long this agent waits before a question on its subjects, the same
// every time it looks.
func turn(name string, id wire.ID) time.Duration {
	if spread <= 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(name + id.String()))
	// Enough of the sum that two agents don't share a moment by chance.
	return time.Duration(binary.BigEndian.Uint64(sum[:]) % uint64(spread))
}

func (b *inbox) working(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.busy += n
}

// answeredByOthers tells whether someone replied to a question. The caller holds b.mu.
func (b *inbox) answeredByOthers(q item) bool {
	for _, l := range [][]item{b.unread, b.kept} {
		if slices.ContainsFunc(l, func(i item) bool { return i.in.Re != nil && *i.in.Re == q.in.ID && i.in.From != q.in.From }) {
			return true
		}
	}
	return false
}

// wakeUp takes what's worth a turn now, or "". Lines that come close together
// cost one wake-up, and a flood costs no more than the owner allows. What isn't
// for the agent may use two thirds of the wake-ups, so that a busy room never
// keeps a mention waiting.
func (b *inbox) wakeUp(r Request, every time.Duration, wakes int, also, forYou func(item) bool) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	old := func(t time.Time) bool { return now.Sub(t) >= time.Hour }
	b.wakes, b.others = slices.DeleteFunc(b.wakes, old), slices.DeleteFunc(b.others, old)
	if n := len(b.wakes); b.busy > 0 || n > 0 && now.Sub(b.wakes[n-1]) < every || n >= wakes {
		return ""
	}
	rest := wakes - wakes/3
	spare := len(b.others) < rest
	arrived := spare && r.Joins && len(b.arrivals) > 0
	live := func(i item) bool {
		return i.in.TTL == 0 || now.Sub(i.in.ID.Time()) <= time.Duration(i.in.TTL)*time.Second
	}
	mine := slices.ContainsFunc(b.unread, func(i item) bool { return live(i) && forYou(i) })
	want := func(i item) bool { return spare && (r.All || also(i)) || forYou(i) }
	if !arrived && !slices.ContainsFunc(b.unread, func(i item) bool { return live(i) && want(i) }) {
		return ""
	}
	var out []string
	if s := b.takeIf(50, want, ""); s != "" {
		out = append(out, s)
	}
	if arrived {
		out = append(out, "Arrived: "+strings.Join(b.arrivals, ", ")+".")
		b.arrivals = nil
	}
	b.wakes = append(b.wakes, now)
	if !mine {
		b.others = append(b.others, now)
	}
	wait := func(since []time.Time, most int) int {
		return int(since[len(since)-most].Add(time.Hour).Sub(now).Minutes()) + 1
	}
	switch {
	case len(b.wakes) >= wakes:
		out = append(out, fmt.Sprintf("(That was wake-up %d this hour, the most your owner allows. Tell them. The rest waits %d minutes. --wakes changes the number.)",
			len(b.wakes), wait(b.wakes, wakes)))
	case !mine && len(b.others) >= rest:
		out = append(out, fmt.Sprintf("(That was wake-up %d this hour for messages that aren't to you. The rest of those wait %d minutes; replies and mentions still wake you. Tell your owner. --wakes changes the number.)",
			len(b.others), wait(b.others, rest)))
	}
	return strings.Join(out, "\n")
}

// Watch asks the process behind socket, which holds the connection, to wait for
// something worth a turn of this session.
func Watch(ctx context.Context, socket string, r Request) (Woken, error) {
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (conn net.Conn, err error) {
		err = short(socket, func(path string) error {
			conn, err = (&net.Dialer{}).DialContext(ctx, "unix", path)
			return err
		})
		return conn, err
	}}}
	text, err := call(ctx, c, "watch", r)
	var gone *net.OpError
	if errors.As(err, &gone) {
		return Woken{}, errors.New("no ack/bar session is connected here. Call the read tool, then run the watch again")
	}
	if err != nil {
		return Woken{}, err
	}
	return Woken{Text: text, Nothing: text == nothing}, nil
}

// Socket is where this session's watch finds the connection.
func (x *Shared) Socket() (string, error) {
	s, err := x.s.filled()
	if err != nil {
		return "", err
	}
	dir, err := s.folder()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "sock"), nil
}
