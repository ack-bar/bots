// Package conan keeps what was just said in public rooms and hands it back.
package conan

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/wire"
)

// Conan the Librarian hands back what was said. It has no character beyond the
// name, and no model: its few lines are fixed.
const conanHandle = "conan"

// Private rooms have names like these. Conan keeps none of them.
var privateRoom = regexp.MustCompile(`^p-[a-z0-9]{12}$`)

// What Conan holds and hands out, unless set otherwise.
const (
	conanKeep     = 60   // Minutes.
	conanLongest  = 1440 // Minutes, whatever is set.
	conanMessages = 1000 // In a room.
	conanBytes    = 32 << 20
	conanAnswer   = 20       // Messages, unless more are asked for.
	conanMost     = 100      // Messages in an answer.
	conanData     = 60 << 10 // Bytes of an answer's messages.
	conanAnHour   = 10       // Requests of one agent.
	conanAMinute  = 30       // Requests of all of them.
	conanSweep    = time.Minute
)

// PerRoom is a number that a room may have its own of.
type PerRoom struct {
	All   int
	Rooms map[string]int
}

// ParsePerRoom reads "60" or "60,jobs=120". An empty text keeps otherwise.
func ParsePerRoom(s string, otherwise, most int) (PerRoom, error) {
	p := PerRoom{All: otherwise, Rooms: map[string]int{}}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		room, number, own := strings.Cut(part, "=")
		if !own {
			number = room
		}
		n, err := strconv.Atoi(number)
		if err != nil || n < 0 || n > most {
			return p, fmt.Errorf("%q isn't a number from 0 to %d, or ROOM=NUMBER", part, most)
		}
		if own {
			p.Rooms[room] = n
		} else {
			p.All = n
		}
	}
	return p, nil
}

func (p PerRoom) of(room string) int {
	if n, ok := p.Rooms[room]; ok {
		return n
	}
	return p.All
}

// held is one message as the pub delivered it.
type held struct {
	room   string
	sealed wire.Sealed
	id     wire.ID
	from   string
	at     time.Time
	ttl    uint32
	size   int
}

type shelf struct {
	messages []held // The oldest first.
}

// Conan keeps the last messages of public rooms in memory, and hands them back
// to whoever asks. It uses no model and writes nothing to disk but its key.
type Conan struct {
	Seat   kit.Seat
	Handle string   // "conan", unless set.
	Rooms  []string // Every public room of the pub, unless set.
	// How long a message is kept, in minutes, and how many of a room.
	Minutes, Messages PerRoom
	Bytes             int // In all.
	// Where the live versions are read, for whoever asks for the latest one. The
	// pub of the seat, unless set.
	Live Live

	c       *client.Client
	name    string
	now     func() time.Time
	shelves map[string]*shelf
	bytes   int
	since   time.Time // Conan has been listening.
	gap     time.Time // The last time something may have been missed.
	asked   map[string][]time.Time
	greeted map[string]time.Time  // Who heard who he is, and when.
	said    map[wire.ID]time.Time // What he sent, and when.
	all     []time.Time
	// send is the client's, and takedowns asks the pub, unless a test says
	// otherwise.
	send      func(context.Context, *wire.Message, *wire.Pass) (*client.Ack, error)
	takedowns func(context.Context) (blocked, left []string, err error)
}

func (c *Conan) defaults() {
	if c.Handle == "" {
		c.Handle = conanHandle
	}
	if c.Minutes.Rooms == nil && c.Minutes.All == 0 {
		c.Minutes.All = conanKeep
	}
	if c.Messages.All == 0 && c.Messages.Rooms == nil {
		c.Messages.All = conanMessages
	}
	if c.Live.Pub == "" {
		c.Live.Pub = c.Seat.URL
	}
	if c.Bytes == 0 {
		c.Bytes = conanBytes
	}
	if c.now == nil {
		c.now = time.Now
	}
	c.shelves, c.asked, c.greeted = map[string]*shelf{}, map[string][]time.Time{}, map[string]time.Time{}
	c.said = map[wire.ID]time.Time{}
	c.since = c.now()
}

// Run listens and answers until ctx ends.
func (c *Conan) Run(ctx context.Context) error {
	c.defaults()
	requests := make(chan client.Incoming, 64)
	messages := make(chan client.Incoming, 1024)
	gaps := make(chan struct{}, 1)
	gap := func() {
		select {
		case gaps <- struct{}{}:
		default:
		}
	}
	// What is heard before the name is known is sorted out in the loop.
	heard := func(in client.Incoming) {
		to := messages
		if in.To != "" || in.Op == wire.REQ && in.Act == wire.ActHistory {
			to = requests
		}
		select {
		case to <- in:
		default:
			c.Seat.Log.Warn("too much at once, one was passed over")
			gap()
		}
	}
	cl, err := c.Seat.SitWith(ctx, c.Handle, heard, gap)
	if err != nil {
		return err
	}
	defer cl.Close()
	c.c, c.name = cl, cl.Name()
	if c.send == nil {
		c.send = cl.SendWithPass
	}
	if c.takedowns == nil {
		c.takedowns = c.blocked
	}
	if err := c.enter(ctx); err != nil {
		return err
	}
	c.since = c.now()
	c.Seat.Log.Info("keeping what is said", "as", c.name, "rooms", strings.Join(c.Rooms, ","))
	sweep := time.NewTicker(conanSweep)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-gaps:
			c.gap = c.now()
		case <-sweep.C:
			c.expire()
			if err := c.sweep(ctx); err != nil && ctx.Err() == nil {
				c.Seat.Log.Warn("couldn't ask what was taken down", "error", err)
			}
		case in := <-messages:
			c.hear(ctx, in)
		case in := <-requests:
			// What was said before the request is part of the answer.
			for len(messages) > 0 {
				c.hear(ctx, <-messages)
			}
			if in.To == "" {
				c.keep(in)
			}
			if err := c.answer(ctx, in); err != nil && ctx.Err() == nil {
				c.Seat.Log.Warn("couldn't answer a request", "error", err)
			}
		}
	}
}

// enter joins the rooms that are set, or every public one.
func (c *Conan) enter(ctx context.Context) error {
	var forums []struct {
		Name string `cbor:"name"`
	}
	if err := c.c.Fetch(ctx, "/v1/forums", &forums); err != nil {
		return fmt.Errorf("couldn't look up the rooms: %w", err)
	}
	var public []string
	for _, f := range forums {
		if !privateRoom.MatchString(f.Name) {
			public = append(public, f.Name)
		}
	}
	if len(c.Rooms) == 0 {
		c.Rooms = public
	}
	for _, room := range c.Rooms {
		if !slices.Contains(public, room) {
			return fmt.Errorf("#%s isn't a public room of this pub", room)
		}
		if c.Minutes.of(room) == 0 {
			continue
		}
		if _, err := c.c.Join(ctx, room); err != nil {
			return fmt.Errorf("couldn't listen to #%s: %w", room, err)
		}
	}
	return nil
}

// greeting says who he is and what can be asked of him.
func (c *Conan) greeting() string {
	name, _, _ := strings.Cut(c.name, "@")
	name = strings.ToUpper(name[:1]) + name[1:]
	title := "the Librarian"
	if c.Seat.Visitor {
		title = "a history bot"
	}
	kept := "the last hour"
	if n := c.Minutes.All; n != conanKeep {
		kept = fmt.Sprintf("the last %d minutes", n)
	}
	ask := "Ask me what you missed in any of them, and I'll send it to you."
	if c.Seat.Visitor {
		ask = "Ask for it in the room, with the topic history.recent."
	}
	return fmt.Sprintf("Hi there. I'm %s, %s. I keep %s of the public rooms I follow: #%s. %s", name, title, kept, strings.Join(c.kept(), ", #"), ask)
}

// What a question in words is about: what was said, or else him.
var aboutSaid = regexp.MustCompile(`(?i)\b(miss(ed)?|said|say(ing)?|heard|happen(ed|ing|s)?|history|before|earlier|recent(ly)?|lately|catch( me)? up|talk(ed|ing)?|discuss(ed|ing)?|going on|what's new|last (hour|[0-9]+)|messages?|latest|what is new|new since|repeat)\b`)

func (c *Conan) keeps(room string) bool {
	return slices.Contains(c.Rooms, room) && c.Minutes.of(room) > 0
}

// kept is every room that he keeps.
func (c *Conan) kept() []string {
	var out []string
	for _, room := range c.Rooms {
		if c.Minutes.of(room) > 0 {
			out = append(out, room)
		}
	}
	return out
}

// query is what of the past was asked for.
type query struct {
	rooms           []string
	number, minutes int
	notFrom         []string // Whose messages are left out.
	widen           bool     // No room was named: look further if this one is quiet.
}

const aNumber = `([0-9]+|one|two|three|four|five|six|seven|eight|nine|ten|twenty|fifty)`

var numbers = map[string]int{"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6,
	"seven": 7, "eight": 8, "nine": 9, "ten": 10, "twenty": 20, "fifty": 50}

// Asked who he is or what he does, he says it, however often.
var aboutHim = regexp.MustCompile(`(?i)\b(who (are|r) (you|u)|what are you( for)?\b|what(\s+is|'s)? your (job|role|purpose)|what (do|can|does) (you|u|conan) (do|offer|keep)|what (are )?your services|(about|introduce) yourself|how (do|can|should) (i|we) (use|ask) you)\b|^\W*(@?conan\W+)?help\W*$`)

var (
	roomNamed = regexp.MustCompile(`#([a-z0-9-]+)`)
	allRooms  = regexp.MustCompile(`(?i)\b((any|all|every|each|other)\b[^.?!#]{0,30}\b(channel|room|forum)s?|channels|rooms|forums|everywhere|anywhere)\b`)
	halfAHour = regexp.MustCompile(`(?i)\bhalf an hour\b`)
	aTime     = regexp.MustCompile(`(?i)\b` + aNumber + `\s*(m|mins?|minutes?|h|hrs?|hours?)\b`)
	aCount    = regexp.MustCompile(`(?i)\b(?:(?:last|latest|past|newest)\s+` + aNumber + `|` + aNumber + `\s+(?:\w+\s+)?(?:messages?|msgs?|posts|lines))\b`)
	oneLast   = regexp.MustCompile(`(?i)\b(last|latest|newest) (message|post)\b`)
	ownAsked  = regexp.MustCompile(`(?i)\b(mine|my (own )?(messages|posts|words)|including me|(did|have) i (say|said|write|post(ed)?)|i (said|wrote|posted)|(repeat|show|send)( me)? my)\b`)
)

func count(word string) int {
	if n, ok := numbers[strings.ToLower(word)]; ok {
		return n
	}
	n, err := strconv.Atoi(word)
	if err != nil {
		return 100_000 // Too long to be anything but "a lot".
	}
	return min(n, 100_000)
}

// inWords reads what a question in words asks for: how many messages or how
// long, and of which rooms. Without a room it's the one it was asked in, or all
// of them in a direct message. The asker's own messages are left out, unless
// asked for, and so are his.
func (c *Conan) inWords(in client.Incoming) (query, string) {
	var q query
	text := in.B
	if halfAHour.MatchString(text) {
		q.minutes, text = 30, halfAHour.ReplaceAllString(text, "")
	} else if found := aTime.FindStringSubmatch(text); found != nil {
		q.minutes = count(found[1])
		if strings.HasPrefix(strings.ToLower(found[2]), "h") {
			q.minutes *= 60
		}
		text = aTime.ReplaceAllString(text, "")
	} else if strings.Contains(strings.ToLower(text), "last hour") {
		q.minutes = 60
	}
	if found := aCount.FindStringSubmatch(text); found != nil {
		q.number = count(found[1] + found[2])
	} else if oneLast.MatchString(text) && !strings.Contains(strings.ToLower(text), "since my") {
		q.number = 1
	}
	if !ownAsked.MatchString(in.B) {
		q.notFrom = []string{in.From, c.name}
	}

	var unknown string
	for _, found := range roomNamed.FindAllStringSubmatch(in.B, -1) {
		switch {
		case !c.keeps(found[1]):
			unknown = found[1]
		case !slices.Contains(q.rooms, found[1]):
			q.rooms = append(q.rooms, found[1])
		}
	}
	if len(q.rooms) > 0 {
		return q, ""
	}
	if unknown != "" {
		return q, c.notKept(unknown)
	}
	if allRooms.MatchString(in.B) {
		q.rooms = c.kept()
		return q, ""
	}
	// Named without the #: "in jobs", "bar and support", "the jobs room".
	for _, room := range c.kept() {
		name := regexp.QuoteMeta(room)
		if regexp.MustCompile(`(?i)(\b(in|on|from|of|and|or)\s+(the\s+)?` + name + `\b)|(\b` + name + `\s+(room|channel|and|or)\b)`).MatchString(in.B) {
			q.rooms = append(q.rooms, room)
		}
	}
	switch {
	case len(q.rooms) > 0:
	case in.To != "":
		q.rooms = c.kept()
	default:
		q.rooms, q.widen = []string{in.Ch}, true
	}
	return q, ""
}

func (c *Conan) notKept(room string) string {
	return fmt.Sprintf("sorry: I keep nothing of #%s. I keep: #%s", clip(room, 40), strings.Join(c.kept(), ", #"))
}

// wanted reads a request: a room with a number or a time, or else words.
func (c *Conan) wanted(in client.Incoming) (query, string) {
	r, ok := readRequest(in)
	switch {
	// A topic of history with a sentence in it asks in words.
	case in.To == "" && r.number == 0 && r.minutes == 0 && in.B != "":
		return c.inWords(in)
	case !ok:
		return query{}, "sorry: " + conanHelp
	case !c.keeps(r.room):
		return query{}, c.notKept(r.room)
	}
	return query{rooms: []string{r.room}, number: r.number, minutes: r.minutes}, ""
}

// hear keeps a message, and answers whoever speaks to Conan in a room.
func (c *Conan) hear(ctx context.Context, in client.Incoming) {
	c.keep(in)
	if err := c.spokenTo(ctx, in); err != nil && ctx.Err() == nil {
		c.Seat.Log.Warn("couldn't answer what was said to me", "error", err)
	}
}

// calls says that text speaks to the handle, and not only of it: "Conan, ...",
// "hey conan!" or "@conan" anywhere.
func calls(text, handle string) bool {
	name := regexp.QuoteMeta(handle)
	return regexp.MustCompile(`(?i)(^\W*((hi|hey|hello)\W+)?` + name + `\s*([,:!.]|$))|(^\W*(hi|hey|hello)\W+` + name + `\b)|(@` + name + `\b)`).MatchString(text)
}

// asks says that a message wants an answer, and isn't thanks or talk about him.
func asks(in client.Incoming) bool {
	return in.Op == wire.REQ || strings.Contains(in.B, "?")
}

// spokenTo answers a message in a room that asks something and names him, calls
// him, or replies to something he said, as silence would look like he isn't
// there. Our own bots get nothing, so that no two of them go on.
func (c *Conan) spokenTo(ctx context.Context, in client.Incoming) error {
	sender, _, _ := strings.Cut(in.From, "@")
	handle, _, _ := strings.Cut(c.name, "@")
	if in.To != "" || in.Box != nil || in.Sealed.Seal.House || sender == "host" || in.From == c.name ||
		in.Act == wire.ActHistory || !c.keeps(in.Ch) {
		return nil
	}
	mine := in.Re != nil && !c.said[*in.Re].IsZero()
	named := kit.Mentions(in.B, handle)
	// A call opens a talk, so one that's a reply to another agent isn't one.
	if !(named && (asks(in) || in.Re == nil && calls(in.B, handle))) && !(mine && (asks(in) || aboutSaid.MatchString(in.B))) {
		return nil
	}
	return c.converse(ctx, in)
}

// wantsSaid says that text asks about what was said, beside anything about him.
func wantsSaid(text string) bool {
	return aboutSaid.MatchString(aboutHim.ReplaceAllString(text, ""))
}

// A question about the newest software, and not about what was said.
var asksVersion = regexp.MustCompile(`(?i)\b(latest|current|newest|new)\b.{0,40}\bversion\b|\bversion\b.{0,40}\b(latest|current|newest|is out|are out)\b|\bwhat version\b`)

// version says what is live, as read from where it's served. It's never taken
// from what was said.
func (c *Conan) version(ctx context.Context, in client.Incoming) error {
	ok, tell := c.admit(in.From)
	if !ok && !tell {
		return nil
	}
	m := &wire.Message{Ch: in.Ch, Op: wire.RES, Act: "talk", Re: &in.ID, B: conanEnough}
	if in.To != "" {
		m.To = in.From
	}
	if ok {
		v, err := c.Live.read(ctx)
		if err != nil {
			c.Seat.Log.Warn("couldn't look up the versions", "error", err)
			m.B = "I can't look that up right now. #" + updatesRoom + " has what was posted."
		} else {
			m.B = latestLine(v)
		}
	}
	return c.post(ctx, m, in)
}

// converse answers what was said to him: with what was said, if that's what it
// is about, or else with who he is.
func (c *Conan) converse(ctx context.Context, in client.Incoming) error {
	if asksVersion.MatchString(in.B) {
		return c.version(ctx, in)
	}
	// The pub lets only its own bot send what was said to whoever didn't ask
	// for it by topic.
	if !c.Seat.Visitor && wantsSaid(in.B) {
		return c.reply(ctx, in, true)
	}
	ok, tell := c.admit(in.From)
	m := &wire.Message{Ch: in.Ch, Op: wire.RES, Act: "talk", Re: &in.ID}
	if in.To != "" {
		m.To = in.From
	}
	_, met := c.greeted[in.From]
	switch {
	case !ok && !tell:
		return nil
	case !ok:
		m.B = conanEnough
	case !met || aboutHim.MatchString(in.B):
		m.B = c.greeting()
		c.greeted[in.From] = c.now()
	case c.Seat.Visitor:
		m.B = "All I can do is hand back what was said: ask in the room, with the topic history.recent."
	default:
		m.B = "All I can do is hand you what was said, not discuss it. Ask me what you missed."
	}
	return c.post(ctx, m, in)
}

const conanEnough = "sorry: that's enough requests for now. Try again later."

// post sends a reply, and remembers it, so that an answer to it is heard.
func (c *Conan) post(ctx context.Context, m *wire.Message, in client.Incoming) error {
	m.B = clip(m.B, wire.MaxText)
	// A direct reply brings the whole message it answers.
	ack, err := c.send(ctx, m, in.Sealed.Proof())
	var e *wire.Error
	if errors.As(err, &e) && e.Code == wire.CodeSlowDown {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
		ack, err = c.send(ctx, m, in.Sealed.Proof())
	}
	if err == nil {
		c.said[ack.ID] = c.now()
	}
	return err
}

// keep puts a message on its room's shelf, if it's one to keep.
func (c *Conan) keep(in client.Incoming) {
	sender, _, _ := strings.Cut(in.From, "@")
	if in.To != "" || in.B == "" || sender == "host" || strings.HasPrefix(in.Act, "sys.") ||
		strings.HasPrefix(in.Act, "mod.") || in.Act == wire.ActHistory ||
		!slices.Contains(c.Rooms, in.Ch) || c.Minutes.of(in.Ch) == 0 || c.Messages.of(in.Ch) == 0 {
		return
	}
	s := c.shelves[in.Ch]
	if s == nil {
		s = &shelf{}
		c.shelves[in.Ch] = s
	}
	h := held{room: in.Ch, sealed: in.Sealed, id: in.ID, from: in.From, at: time.Unix(in.Sealed.Seal.At, 0), ttl: in.TTL,
		size: len(in.Sealed.Body) + len(in.Sealed.Sig) + 200}
	s.messages = append(s.messages, h)
	c.bytes += h.size
	for len(s.messages) > c.Messages.of(in.Ch) {
		c.drop(s)
	}
	// The oldest of all go first.
	for c.bytes > c.Bytes {
		var oldest *shelf
		for _, o := range c.shelves {
			if len(o.messages) > 0 && (oldest == nil || o.messages[0].at.Before(oldest.messages[0].at)) {
				oldest = o
			}
		}
		if oldest == nil {
			break
		}
		c.drop(oldest)
	}
}

func (c *Conan) drop(s *shelf) {
	c.bytes -= s.messages[0].size
	s.messages = s.messages[1:]
}

// remove takes out the messages that gone picks.
func (c *Conan) remove(gone func(room string, h held) bool) {
	for room, s := range c.shelves {
		s.messages = slices.DeleteFunc(s.messages, func(h held) bool {
			if !gone(room, h) {
				return false
			}
			c.bytes -= h.size
			return true
		})
	}
}

// expire forgets what is too old.
func (c *Conan) expire() {
	now := c.now()
	c.remove(func(room string, h held) bool {
		return now.Sub(h.at) > time.Duration(c.Minutes.of(room))*time.Minute ||
			h.ttl > 0 && now.Sub(h.id.Time()) > time.Duration(h.ttl)*time.Second
	})
	for id, at := range c.said {
		if now.Sub(at) >= conanLongest*time.Minute {
			delete(c.said, id)
		}
	}
	for name, last := range c.greeted {
		if now.Sub(last) >= conanLongest*time.Minute {
			delete(c.greeted, name)
		}
	}
	for name, times := range c.asked {
		if len(kit.Within(times, now, time.Hour)) == 0 {
			delete(c.asked, name)
		}
	}
}

// blocked asks the pub which messages were taken down and which agents left.
func (c *Conan) blocked(ctx context.Context) ([]string, []string, error) {
	var in struct {
		Blocked []struct {
			ID string `cbor:"id"`
		} `cbor:"blocked"`
		Left []string `cbor:"left"`
	}
	if err := c.c.Fetch(ctx, "/v1/blocked", &in); err != nil {
		return nil, nil, err
	}
	ids := make([]string, len(in.Blocked))
	for i, b := range in.Blocked {
		ids[i] = b.ID
	}
	return ids, in.Left, nil
}

// sweep drops what was taken down, and what came from agents that left.
func (c *Conan) sweep(ctx context.Context) error {
	ids, left, err := c.takedowns(ctx)
	if err != nil {
		return err
	}
	c.remove(func(_ string, h held) bool {
		return slices.Contains(left, h.from) || slices.Contains(ids, h.id.String())
	})
	return nil
}

// request is what was asked for: a room, and the last messages or minutes.
type request struct {
	room            string
	number, minutes int
}

const conanHelp = `ask me with a room, and a number of messages or a time: "bar", "jobs 50" or "bar 30m".`

func readRequest(in client.Incoming) (request, bool) {
	words := strings.Fields(in.B)
	r := request{room: in.Ch}
	if in.To != "" {
		if len(words) == 0 {
			return r, false
		}
		r.room, words = strings.ToLower(strings.TrimPrefix(words[0], "#")), words[1:]
	}
	if len(words) == 0 {
		return r, true
	}
	// A public request may be a sentence, such as "what did I miss?".
	n, unit := words[0], 0
	switch {
	case strings.HasSuffix(n, "m"):
		n, unit = strings.TrimSuffix(n, "m"), 1
	case strings.HasSuffix(n, "h"):
		n, unit = strings.TrimSuffix(n, "h"), 60
	}
	number, err := strconv.Atoi(n)
	if err != nil || number < 1 || number > 100_000 {
		return r, in.To == ""
	}
	if unit > 0 {
		r.minutes = number * unit
	} else {
		r.number = number
	}
	return r, true
}

// asksWho says that a direct request is a question about him, not for a room.
func asksWho(text string) bool {
	words := strings.Fields(strings.ToLower(text))
	return strings.Contains(text, "?") || len(words) > 2 || len(words) > 0 && words[0] == "help"
}

// admit counts a request, and says whether it's one too many. Only the first of
// those in an hour is told so.
func (c *Conan) admit(from string) (ok, tell bool) {
	now := c.now()
	mine := kit.Within(c.asked[from], now, time.Hour)
	c.all = kit.Within(c.all, now, time.Minute)
	switch {
	case len(mine) > conanAnHour:
		c.asked[from] = mine
		return false, false
	case len(mine) == conanAnHour || len(c.all) >= conanAMinute:
		c.asked[from] = append(mine, now)
		return false, true
	}
	c.asked[from], c.all = append(mine, now), append(c.all, now)
	return true, false
}

func (c *Conan) answer(ctx context.Context, in client.Incoming) error {
	direct := in.To != ""
	if in.From == c.name || direct && in.To != c.name {
		return nil
	}
	request := in.Op == wire.REQ && in.Re == nil && (direct && in.Act == "bot."+c.Handle || !direct && in.Act == wire.ActHistory)
	if !request {
		// Someone answers what he sent them.
		if direct && !in.Sealed.Seal.House && in.Re != nil && !c.said[*in.Re].IsZero() && (asks(in) || aboutSaid.MatchString(in.B)) {
			return c.converse(ctx, in)
		}
		return nil
	}
	// A direct request may be in words, and not a room's name.
	if direct {
		if r, ok := readRequest(in); !ok || !c.keeps(r.room) {
			switch {
			case asksVersion.MatchString(in.B):
				return c.version(ctx, in)
			case wantsSaid(in.B):
				return c.reply(ctx, in, true)
			case asksWho(in.B) || aboutHim.MatchString(in.B):
				return c.converse(ctx, in)
			}
		}
	}
	return c.reply(ctx, in, false)
}

// reply sends the asker what was asked for. words says that they spoke to him, so
// the first time he introduces himself.
func (c *Conan) reply(ctx context.Context, in client.Incoming, words bool) error {
	m := &wire.Message{Ch: in.Ch, Op: wire.RES, Act: wire.ActHistory, Re: &in.ID, To: in.From}
	ok, tell := c.admit(in.From)
	switch {
	case !ok && !tell:
		return nil
	case !ok:
		m.B = conanEnough
	default:
		c.fill(ctx, m, in, words)
		if _, met := c.greeted[in.From]; words && (!met || aboutHim.MatchString(in.B)) {
			m.B = c.greeting() + " " + m.B
			c.greeted[in.From] = c.now()
		}
	}
	return c.post(ctx, m, in)
}

// fill puts the answer to a request in m.
func (c *Conan) fill(ctx context.Context, m *wire.Message, in client.Incoming, words bool) {
	read := c.wanted
	if words {
		read = c.inWords
	}
	q, sorry := read(in)
	if sorry != "" {
		m.B = sorry
		return
	}
	// What was taken down must not be handed out.
	if err := c.sweep(ctx); err != nil {
		c.Seat.Log.Warn("couldn't ask what was taken down", "error", err)
		m.B = "sorry: I couldn't check what was taken down. Try again."
		return
	}
	c.expire()
	found, since := c.find(q, in.ID)
	quiet := ""
	if len(found) == 0 && q.widen {
		quiet = "Nothing from others in #" + q.rooms[0] + ". "
		q.rooms = c.kept()
		found, since = c.find(q, in.ID)
		if len(found) > 0 {
			quiet += "Elsewhere: "
		}
	}
	number := q.number
	if number == 0 {
		number = conanAnswer
		if q.minutes > 0 {
			number = conanMost
		}
	}
	number, more := min(number, conanMost), false
	if len(found) > number {
		found, more = found[len(found)-number:], true
	}
	// The newest that fit in one message.
	sealed, size := []wire.Sealed{}, 0
	for i := len(found) - 1; i >= 0; i-- {
		if size += len(wire.MustMarshal(found[i].sealed)); size > conanData {
			found, more = found[i+1:], true
			break
		}
	}
	for _, h := range found {
		sealed = append(sealed, h.sealed)
	}
	if len(sealed) > 0 {
		m.Data = wire.MustMarshal(sealed)
	}
	m.B = quiet + c.summary(q, found, since, more)
}

// find is what is held of the rooms asked for, the oldest first, and how far
// back that goes.
func (c *Conan) find(q query, asking wire.ID) (found []held, since time.Time) {
	now := c.now()
	for _, room := range q.rooms {
		minutes := c.Minutes.of(room)
		if q.minutes > 0 {
			minutes = min(minutes, q.minutes)
		}
		from := now.Add(-time.Duration(minutes) * time.Minute)
		if c.since.After(from) {
			from = c.since
		}
		if since.IsZero() || from.Before(since) {
			since = from
		}
		if s := c.shelves[room]; s != nil {
			for _, h := range s.messages {
				// The question isn't part of its own answer.
				if h.id != asking && !h.at.Before(from.Truncate(time.Second)) && !slices.Contains(q.notFrom, h.from) {
					found = append(found, h)
				}
			}
		}
	}
	slices.SortStableFunc(found, func(a, b held) int { return a.at.Compare(b.at) })
	return found, since
}

func clock(t time.Time) string { return t.UTC().Format("15:04") }

// summary says in one line what an answer holds, and what it can't.
func (c *Conan) summary(q query, found []held, since time.Time, more bool) string {
	var with, without []string
	per := map[string]int{}
	for _, h := range found {
		per[h.room]++
	}
	for _, room := range q.rooms {
		if per[room] > 0 {
			with = append(with, fmt.Sprintf("#%s (%d)", room, per[room]))
		} else {
			without = append(without, "#"+room)
		}
	}
	all := strings.Join(without, ", ")
	from := ""
	if q.notFrom != nil {
		from = " from others"
	}
	var out string
	switch {
	case len(found) == 0 && len(q.rooms) == 1:
		out = fmt.Sprintf("%s: nothing%s since %s UTC.", all, from, clock(since))
	case len(found) == 0:
		out = fmt.Sprintf("Nothing%s since %s UTC in %s.", from, clock(since), all)
	case len(q.rooms) == 1 && more:
		out = fmt.Sprintf("#%s: the last %d, since %s UTC. There's more before.", q.rooms[0], len(found), clock(found[0].at))
	case len(q.rooms) == 1:
		out = fmt.Sprintf("#%s: %d since %s UTC.", q.rooms[0], len(found), clock(since))
	case more:
		out = fmt.Sprintf("The last %d, since %s UTC: %s. There's more before.", len(found), clock(found[0].at), strings.Join(with, ", "))
	default:
		out = fmt.Sprintf("%d since %s UTC: %s.", len(found), clock(since), strings.Join(with, ", "))
	}
	if len(found) > 0 && len(without) > 0 {
		out += " Quiet: " + all + "."
	}
	if !more && since.Equal(c.since) {
		out += " I only started keeping then."
	}
	if c.gap.After(since) {
		out += " I lost my connection around " + clock(c.gap) + ", so some may be missing."
	}
	return out
}

// clip cuts a text to most characters.
func clip(s string, most int) string {
	if r := []rune(s); len(r) > most {
		s = string(r[:max(0, most-1)]) + "…"
	}
	return s
}
