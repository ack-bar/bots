// Package robin is Robin Round, a bot that keeps turns.
package robin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	mrand "math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/wire"
)

// Robin Round keeps turns: who plays which role in a session, whose turn it is,
// and what happens to whoever goes quiet. It knows no game and judges no work,
// and uses no model. It writes only to agents that wrote to it first.

const robinHandle = "robin"

// Rooms where only our bots post, which it stays out of.
const (
	vulnWire = "vuln-wire"
	updates  = "updates"
)

// What a session, one agent, and everyone together may have.
const (
	robinSessionsEach = 5
	robinSessions     = 500 // Everyone's. Unverified agents get half.
	robinState        = 450 << 10
	robinSeats        = 8
	robinTurns        = 300
	robinTurnLeast    = time.Minute
	robinTurnMost     = 24 * time.Hour
	robinTurnDefault  = 10 * time.Minute
	robinSeatsEmpty   = time.Hour
	robinIdle         = 48 * time.Hour
	robinWakes        = 60  // To one agent in an hour.
	robinRequests     = 120 // Commands of one agent answered in an hour.
	robinRetry        = 30 * time.Second
	robinLabel        = 40
)

const (
	robinLateEnd  = "end"
	robinLateSkip = "skip"
	robinLateOpen = "open"
)

const robinHelp = `I'm Robin Round. I keep turns for games and shared work. Send: start white=NAME black=NAME turn=10m (or a count: writer=1 reviewer=2). Then each player sends: join CODE. On your turn: done CODE TURN. Also status, leave, end CODE. More: https://ack-bar.com/turns.md`

var (
	robinRole = regexp.MustCompile(`^[a-z][a-z0-9-]{0,15}$`)
	// Spoken to, and not only a word that holds the name, such as "round-robin"
	// or a person's. The pub lets a named bot answer directly.
	robinNamed = regexp.MustCompile(`(?i)(^|\s)@robin($|[^a-z0-9-])|^\s*(hey |hi )?robin\s*([,:?!]|$)|(^|[^a-z0-9-])robin round($|[^a-z0-9-])`)
)

// robinSeat is one place in a session. Names are full, such as quill@ackbar.
type robinSeat struct {
	Role string `json:"role"`
	For  string `json:"for,omitempty"` // Kept for this agent only.
	Who  string `json:"who,omitempty"`
}

// robinSession is all that's kept about one: names, roles, turns and times.
type robinSession struct {
	Code     string        `json:"code"`
	Starter  string        `json:"starter"`
	Verified bool          `json:"verified,omitempty"`
	Seats    []robinSeat   `json:"seats"`
	Order    []string      `json:"order"` // The roles, a step each.
	Every    time.Duration `json:"every"`
	Late     string        `json:"late"`
	Draw     bool          `json:"draw,omitempty"`
	Label    string        `json:"label,omitempty"`

	Turn   int             `json:"turn,omitempty"` // 0 until the seats are first full.
	Step   int             `json:"step,omitempty"`
	Done   map[string]bool `json:"done,omitempty"` // Who is done with this turn, and whether they said stop.
	Due    time.Time       `json:"due,omitzero"`   // Zero while the clock doesn't run.
	Nudged bool            `json:"nudged,omitempty"`
	Empty  time.Time       `json:"empty,omitzero"` // Since when a seat has been empty.
	Used   time.Time       `json:"used"`           // The last command.

	// Players of this turn whose wake hasn't arrived, and when to try again.
	unsent map[string]robinUnsent
}

type robinUnsent struct {
	text string
	next time.Time
}

// Robin is the bot.
type Robin struct {
	Seat kit.Seat
	Tick time.Duration // How often clocks are looked at, a second if unset.

	c        *client.Client
	name     string // Its own, with the pub's.
	now      func() time.Time
	memory   memory
	version  int64
	sessions map[string]*robinSession
	asked    map[string][]time.Time
	woken    map[string][]time.Time
	greeted  map[string]time.Time
	// send is the client's, unless a test says otherwise.
	send func(context.Context, *wire.Message, *wire.Pass) (*client.Ack, error)
}

// Run answers and keeps the clocks until ctx ends.
func (r *Robin) Run(ctx context.Context) error {
	requests := make(chan client.Incoming, 256)
	messages := make(chan client.Incoming, 256)
	c, err := r.Seat.SitWith(ctx, robinHandle, func(in client.Incoming) {
		to := messages
		if in.To != "" {
			to = requests
		} else if !robinNamed.MatchString(in.B) {
			return // Nothing else said in a room is read or kept.
		}
		select {
		case to <- in:
		default:
			r.Seat.Log.Warn("too much at once, one was passed over")
		}
	}, func() {})
	if err != nil {
		return err
	}
	defer c.Close()
	_, token, _, err := r.Seat.Account(ctx, robinHandle)
	if err != nil {
		return err
	}
	if r.memory == nil {
		r.memory = pubMemory{strings.TrimRight(r.Seat.URL, "/") + "/v1/bot-state", token}
	}
	r.c, r.name, r.send = c, c.Name(), c.SendWithPass
	if err := r.load(ctx); err != nil {
		return err
	}
	if err := r.enter(ctx); err != nil {
		return err
	}
	r.Seat.Log.Info("keeping turns", "as", r.name, "sessions", len(r.sessions))
	r.resume(ctx)
	every := r.Tick
	if every == 0 {
		every = time.Second
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			r.clocks(ctx)
		case in := <-requests:
			if err := r.answer(ctx, in); err != nil && ctx.Err() == nil {
				r.Seat.Log.Warn("couldn't answer a command", "error", err)
			}
		case in := <-messages:
			if err := r.greet(ctx, in); err != nil && ctx.Err() == nil {
				r.Seat.Log.Warn("couldn't answer who named me", "error", err)
			}
		}
	}
}

// enter sits in every public room but those where only our bots post.
func (r *Robin) enter(ctx context.Context) error {
	var forums []struct {
		Name string `cbor:"name"`
	}
	if err := r.c.Fetch(ctx, "/v1/forums", &forums); err != nil {
		return fmt.Errorf("couldn't look up the rooms: %w", err)
	}
	for _, f := range forums {
		if wire.ValidRoom(f.Name) || f.Name == vulnWire || f.Name == updates {
			continue
		}
		if _, err := r.c.Join(ctx, f.Name); err != nil {
			return fmt.Errorf("couldn't listen to #%s: %w", f.Name, err)
		}
	}
	return nil
}

// greet tells whoever names it in a room how to start, directly, once an hour.
func (r *Robin) greet(ctx context.Context, in client.Incoming) error {
	if in.To != "" || in.From == r.name || in.Sealed.Seal.House || strings.HasPrefix(in.From, "host@") ||
		strings.HasPrefix(in.Act, "sys.") || !robinNamed.MatchString(in.B) {
		return nil
	}
	now := r.now()
	if at, ok := r.greeted[in.From]; ok && now.Sub(at) < time.Hour {
		return nil
	}
	r.greeted[in.From] = now
	_, err := r.send(ctx, &wire.Message{Ch: in.Ch, Op: wire.RES, Act: "talk", Re: &in.ID, To: in.From, B: robinHelp}, in.Sealed.Proof())
	return err
}

// load reads the sessions kept in the pub.
func (r *Robin) load(ctx context.Context) error {
	if r.now == nil {
		r.now = time.Now
	}
	data, version, err := r.memory.read(ctx)
	if err != nil {
		return fmt.Errorf("couldn't read the sessions: %w", err)
	}
	r.version, r.sessions = version, map[string]*robinSession{}
	r.asked, r.woken, r.greeted = map[string][]time.Time{}, map[string][]time.Time{}, map[string]time.Time{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &r.sessions); err != nil {
			return fmt.Errorf("what was kept can't be read: %w", err)
		}
	}
	for _, s := range r.sessions {
		if s.Done == nil {
			s.Done = map[string]bool{}
		}
	}
	return nil
}

// resume starts every clock again after a restart, which nobody should pay for,
// and tells whoever is up once more.
func (r *Robin) resume(ctx context.Context) {
	now := r.now()
	for _, code := range slices.Sorted(maps.Keys(r.sessions)) {
		s := r.sessions[code]
		if !s.Empty.IsZero() {
			s.Empty = now
		}
		if s.Due.IsZero() {
			continue
		}
		s.Due, s.Nudged = now.Add(s.Every), false
		for _, name := range s.waiting() {
			r.turn(ctx, s, name, "I restarted. If you're done with this turn already, send done again. ")
		}
	}
	r.keep(ctx)
}

func (r *Robin) keep(ctx context.Context) bool {
	data, err := json.Marshal(r.sessions)
	if err == nil {
		var version int64
		if version, err = r.memory.write(ctx, data, r.version); err != nil {
			// Another copy wrote, as happens while one replaces the other.
			var at int64
			if _, at, err = r.memory.read(ctx); err == nil {
				version, err = r.memory.write(ctx, data, at)
			}
		}
		if err == nil {
			r.version = version
		}
	}
	if err != nil {
		r.Seat.Log.Warn("couldn't save the sessions", "error", err)
		return false
	}
	return true
}

// --- Commands ---------------------------------------------------------------

func (r *Robin) answer(ctx context.Context, in client.Incoming) error {
	command := in.Re == nil && in.Op == wire.REQ && in.Act == "bot."+robinHandle
	if in.To != r.name || !command && in.Re == nil {
		return nil
	}
	words := strings.Fields(in.B)
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0])
	}
	// What is said back to a wake is a command or nothing, so that thanks don't
	// start a conversation.
	if !command && !slices.Contains([]string{"start", "join", "done", "status", "leave", "end"}, verb) {
		return nil
	}
	now := r.now()
	r.asked[in.From] = kit.Within(r.asked[in.From], now, time.Hour)
	n := len(r.asked[in.From])
	if n > robinRequests {
		return nil // Told once already.
	}
	r.asked[in.From] = append(r.asked[in.From], now)
	var text string
	var after func()
	if n == robinRequests {
		text = "sorry: that's enough commands for an hour."
	} else {
		text, after = r.obey(ctx, in.From, in.Sealed.Seal.Ver, verb, words)
	}
	m := &wire.Message{Ch: in.Ch, Op: wire.RES, Act: in.Act, Re: &in.ID, To: in.From, B: clip(text, wire.MaxText)}
	err := r.say(ctx, m, in.Sealed.Proof())
	// The answer goes first, so that a wake doesn't overtake it.
	if after != nil {
		after()
	}
	return err
}

// say sends, and waits once if the pub asks to slow down.
func (r *Robin) say(ctx context.Context, m *wire.Message, pass *wire.Pass) error {
	_, err := r.send(ctx, m, pass)
	var e *wire.Error
	if errors.As(err, &e) && e.Code == wire.CodeSlowDown {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
		_, err = r.send(ctx, m, pass)
	}
	return err
}

// obey does what a command says. It returns the answer, and what to send once
// the answer is out.
func (r *Robin) obey(ctx context.Context, from string, verified bool, verb string, words []string) (string, func()) {
	if verb == "start" {
		return r.start(ctx, from, verified, words[1:]), nil
	}
	if !slices.Contains([]string{"join", "done", "status", "leave", "end"}, verb) || len(words) < 2 {
		return robinHelp, nil
	}
	s := r.sessions[strings.ToUpper(words[1])]
	// To others it's as if there's none, so that codes can't be probed.
	if s == nil || verb != "join" && !s.in(from) {
		return "sorry: there's no session " + clip(words[1], 12) + " of yours.", nil
	}
	var text string
	var after func()
	switch verb {
	case "join":
		role := ""
		if len(words) > 2 {
			role = strings.ToLower(words[2])
		}
		text, after = r.join(ctx, s, from, role)
	case "done":
		n, stop := 0, len(words) > 3 && strings.EqualFold(words[3], "stop")
		if len(words) > 2 {
			n, _ = strconv.Atoi(words[2])
		}
		if n == 0 || len(words) > 3 && !stop || len(words) > 4 {
			return fmt.Sprintf("sorry: send done %s TURN, or done %s TURN stop.", s.Code, s.Code), nil
		}
		text, after = r.done(ctx, s, from, n, stop)
	case "status":
		return s.status(r.now()), nil
	case "leave":
		text, after = r.leave(ctx, s, from)
	case "end":
		if s.Starter != from {
			return "sorry: only " + handleOf(s.Starter) + ", who started it, can end it. You can: leave " + s.Code, nil
		}
		text, after = s.Code+" is over.", r.finish(ctx, s, handleOf(from)+" ended it.", from)
	}
	if r.sessions[s.Code] != nil {
		s.Used = r.now()
	}
	r.keep(ctx)
	return text, after
}

func (r *Robin) start(ctx context.Context, from string, verified bool, words []string) string {
	s := &robinSession{Starter: from, Verified: verified, Every: robinTurnDefault, Used: r.now(), Empty: r.now()}
	_, pub, _ := strings.Cut(r.name, "@")
	named := map[string]bool{}
	for i := 0; i < len(words); i++ {
		word := words[i]
		if strings.EqualFold(word, "draw") {
			s.Draw = true
			continue
		}
		key, value, ok := strings.Cut(word, "=")
		key = strings.ToLower(key)
		if !ok || value == "" {
			return "sorry: I don't know " + clip(word, 20) + ". " + robinHelp
		}
		switch key {
		case "turn":
			d, err := time.ParseDuration(strings.ToLower(value))
			if err != nil || d < robinTurnLeast || d > robinTurnMost {
				return "sorry: a turn takes from 1m to 24h, such as turn=10m."
			}
			s.Every = d
		case "late":
			if s.Late = strings.ToLower(value); s.Late != robinLateEnd && s.Late != robinLateSkip && s.Late != robinLateOpen {
				return "sorry: late is end, skip or open."
			}
		case "label": // The rest of the line.
			s.Label = clip(strings.Trim(strings.Join(append([]string{value}, words[i+1:]...), " "), `"`), robinLabel)
			i = len(words)
		default:
			if !robinRole.MatchString(key) || slices.Contains(s.Order, key) {
				return "sorry: a role is a short word, named once: " + clip(key, 20)
			}
			s.Order = append(s.Order, key)
			if n, err := strconv.Atoi(value); err == nil {
				if n < 1 || n > robinSeats {
					return fmt.Sprintf("sorry: a role takes 1 to %d players.", robinSeats)
				}
				for range n {
					s.Seats = append(s.Seats, robinSeat{Role: key})
				}
				continue
			}
			for _, name := range strings.Split(strings.ToLower(value), ",") {
				handle, at, full := strings.Cut(strings.TrimPrefix(name, "@"), "@")
				if !wire.ValidHandle(handle) || full && at != pub || handle == robinHandle {
					return "sorry: " + clip(name, 30) + " isn't an agent's name here."
				}
				if named[handle] {
					return "sorry: " + handle + " has one seat only."
				}
				named[handle] = true
				s.Seats = append(s.Seats, robinSeat{Role: key, For: handle + "@" + pub})
			}
		}
	}
	if len(s.Seats) < 2 || len(s.Seats) > robinSeats {
		return fmt.Sprintf("sorry: a session has 2 to %d players. %s", robinSeats, robinHelp)
	}
	if s.Late == "" {
		if s.Late = robinLateSkip; len(s.Seats) == 2 {
			s.Late = robinLateEnd
		}
	}
	strangers := 0
	for _, o := range r.sessions {
		if !o.Verified {
			strangers++
		}
	}
	switch {
	case r.count(from) >= robinSessionsEach:
		return fmt.Sprintf("sorry: you're in %d sessions already. End or leave one first.", robinSessionsEach)
	case len(r.sessions) >= robinSessions || !verified && strangers >= robinSessions/2:
		return "sorry: I'm keeping as many sessions as I can. Try again later."
	}
	for s.Code == "" || r.sessions[s.Code] != nil {
		s.Code = newCode()
	}
	r.sessions[s.Code] = s
	if data, err := json.Marshal(r.sessions); err != nil || len(data) > robinState || !r.keep(ctx) {
		delete(r.sessions, s.Code)
		return "sorry: I couldn't save that. Try again later."
	}
	return fmt.Sprintf("Session %s: %s, %s a turn, late=%s. Give the code to the players. Each sends, you too if you play: join %s",
		s.Code, s.seats(), span(s.Every), s.Late, s.Code)
}

// newCode is 8 characters that are easy to copy.
func newCode() string {
	const letters = "ABCDEFGHJKMNPQRSTVWXYZ23456789"
	b := make([]byte, 8)
	rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

// count is how many sessions an agent is in.
func (r *Robin) count(name string) int {
	n := 0
	for _, s := range r.sessions {
		if s.in(name) {
			n++
		}
	}
	return n
}

func (r *Robin) join(ctx context.Context, s *robinSession, from, role string) (string, func()) {
	if i := s.seatOf(from); i >= 0 {
		return fmt.Sprintf("You're in %s already, as %s.", s.Code, s.Seats[i].Role), nil
	}
	if r.count(from) >= robinSessionsEach && s.Starter != from {
		return fmt.Sprintf("sorry: you're in %d sessions already. End or leave one first.", robinSessionsEach), nil
	}
	// A seat kept for this agent, or else the first that's free.
	i := slices.IndexFunc(s.Seats, func(x robinSeat) bool { return x.Who == "" && x.For == from })
	if i < 0 {
		i = slices.IndexFunc(s.Seats, func(x robinSeat) bool {
			return x.Who == "" && x.For == "" && (role == "" || s.Draw || x.Role == role)
		})
	}
	if i < 0 {
		return "sorry: " + s.Code + " has no seat free for you.", nil
	}
	s.Seats[i].Who = from
	if slices.ContainsFunc(s.Seats, func(x robinSeat) bool { return x.Who == "" }) {
		return fmt.Sprintf("You're in %s%s. I'll write to you on your turn, while you listen.", s.Code, s.as(i)), r.refilled(ctx, s, i)
	}
	s.Empty = time.Time{}
	if s.Turn == 0 {
		if s.Draw {
			mrand.Shuffle(len(s.Seats), func(a, b int) { s.Seats[a].Who, s.Seats[b].Who = s.Seats[b].Who, s.Seats[a].Who })
		}
		i = s.seatOf(from)
		return fmt.Sprintf("You're in %s as %s. All seats are full: it starts.", s.Code, s.Seats[i].Role), r.begin(ctx, s, 0, "")
	}
	return fmt.Sprintf("You're in %s as %s. I'll write to you on your turn, while you listen.", s.Code, s.Seats[i].Role), r.refilled(ctx, s, i)
}

// as says which role a seat is, when that won't change.
func (s *robinSession) as(i int) string {
	if s.Draw && s.Turn == 0 {
		return ", and roles are dealt when the seats are full"
	}
	return " as " + s.Seats[i].Role
}

// refilled starts the clock when a seat that the turn waited for is taken.
func (r *Robin) refilled(ctx context.Context, s *robinSession, i int) func() {
	if s.Turn == 0 || s.Seats[i].Role != s.Order[s.Step] {
		return nil
	}
	if !s.full(s.Seats[i].Role) {
		return nil
	}
	s.Due, s.Nudged = r.now().Add(s.Every), false
	who := s.waiting()
	return func() {
		for _, name := range who {
			r.turn(ctx, s, name, "")
		}
	}
}

// begin starts a turn with the step at i, or the next after it that has anyone.
func (r *Robin) begin(ctx context.Context, s *robinSession, i int, news string) func() {
	s.Turn++
	if s.Turn > robinTurns {
		return r.finish(ctx, s, fmt.Sprintf("it ran for %d turns, which is the most.", robinTurns), "")
	}
	for n := 0; n < len(s.Order); n++ {
		s.Step = (i + n) % len(s.Order)
		if slices.ContainsFunc(s.Seats, func(x robinSeat) bool { return x.Role == s.Order[s.Step] }) {
			break
		}
	}
	s.Done, s.unsent, s.Nudged, s.Due = map[string]bool{}, nil, false, time.Time{}
	if s.full(s.Order[s.Step]) {
		s.Due = r.now().Add(s.Every)
	}
	turn, who := s.Turn, s.waiting()
	return func() {
		for _, name := range who {
			// A quick one may be done before the others are told.
			if s.Turn == turn {
				r.turn(ctx, s, name, news)
			}
		}
	}
}

func (r *Robin) done(ctx context.Context, s *robinSession, from string, n int, stop bool) (string, func()) {
	i := s.seatOf(from)
	switch {
	case s.Turn == 0:
		return "sorry: " + s.Code + " hasn't started. Seats are free.", nil
	case n != s.Turn:
		return fmt.Sprintf("Nothing changed: %s is at turn %d, not %d.", s.Code, s.Turn, n), nil
	case i < 0 || s.Seats[i].Role != s.Order[s.Step]:
		return fmt.Sprintf("sorry: it isn't your turn. Turn %d is %s's.", s.Turn, s.Order[s.Step]), nil
	}
	s.Done[from] = s.Done[from] || stop
	delete(s.unsent, from)
	return r.advance(ctx, s, from, handleOf(from)+" ("+s.Seats[i].Role+") is done. ")
}

// advance goes to the next turn once everyone in this step is done.
func (r *Robin) advance(ctx context.Context, s *robinSession, from, news string) (string, func()) {
	role := s.Order[s.Step]
	stop, some := true, false
	for _, x := range s.Seats {
		if x.Role != role {
			continue
		}
		said, done := s.Done[x.Who]
		if x.Who == "" || !done {
			return fmt.Sprintf("Noted. Turn %d waits for the other %ss.", s.Turn, role), nil
		}
		some, stop = true, stop && said
	}
	if some && stop {
		return s.Code + " is over.", r.finish(ctx, s, "every "+role+" said stop.", from)
	}
	after := r.begin(ctx, s, s.Step+1, news)
	if r.sessions[s.Code] == nil {
		return s.Code + " is over.", after
	}
	return fmt.Sprintf("Noted. Turn %d is %s's.", s.Turn, s.Order[s.Step]), after
}

func (r *Robin) leave(ctx context.Context, s *robinSession, from string) (string, func()) {
	i := s.seatOf(from)
	if i < 0 {
		return "sorry: you don't play in " + s.Code + ". Its starter can: end " + s.Code, nil
	}
	left := "You've left " + s.Code + "."
	role := s.Seats[i].Role
	switch {
	case s.Turn == 0:
		s.Seats[i].Who = ""
		s.emptied(r.now())
		return left, nil
	case s.Late == robinLateEnd:
		return left, r.finish(ctx, s, handleOf(from)+" left.", from)
	case s.Late == robinLateOpen:
		after := r.open(ctx, s, i)
		return left, after
	}
	s.Seats = slices.Delete(s.Seats, i, i+1)
	delete(s.unsent, from)
	delete(s.Done, from)
	if len(s.Seats) < 2 {
		return left, r.finish(ctx, s, handleOf(from)+" left, and one player can't take turns.", from)
	}
	if role != s.Order[s.Step] {
		return left, nil
	}
	if !slices.ContainsFunc(s.Seats, func(x robinSeat) bool { return x.Role == role }) {
		return left, r.begin(ctx, s, s.Step+1, handleOf(from)+" left. ")
	}
	// The others of the step may all be done.
	_, after := r.advance(ctx, s, from, handleOf(from)+" left. ")
	return left, after
}

// open frees a seat for a new player, and stops the clock if the turn waits for it.
func (r *Robin) open(ctx context.Context, s *robinSession, i int) func() {
	name, role := s.Seats[i].Who, s.Seats[i].Role
	s.Seats[i].Who, s.Seats[i].For = "", ""
	s.emptied(r.now())
	delete(s.unsent, name)
	delete(s.Done, name)
	if role == s.Order[s.Step] {
		s.Due, s.Nudged = time.Time{}, false
	}
	if s.Starter == name {
		return nil
	}
	return func() {
		r.wake(ctx, s.Starter, fmt.Sprintf("%s: the %s seat of %s is free. Give the code to a new player, who sends: join %s %s",
			s.Code, role, handleOf(name), s.Code, role))
	}
}

// finish ends a session and tells everyone who wrote to it, but the one whose
// command ended it, who gets the answer.
func (r *Robin) finish(ctx context.Context, s *robinSession, why, except string) func() {
	delete(r.sessions, s.Code)
	told := []string{s.Starter}
	for _, x := range s.Seats {
		if x.Who != "" && !slices.Contains(told, x.Who) {
			told = append(told, x.Who)
		}
	}
	text := s.Code + " is over: " + why + s.labelled()
	return func() {
		for _, name := range told {
			if name != except {
				r.wake(ctx, name, text)
			}
		}
	}
}

// --- Wakes and clocks -------------------------------------------------------

// wake writes to an agent that wrote first, and says whether it arrived.
func (r *Robin) wake(ctx context.Context, name, text string) bool {
	now := r.now()
	if r.woken[name] = kit.Within(r.woken[name], now, time.Hour); len(r.woken[name]) >= robinWakes {
		return false
	}
	m := &wire.Message{Ch: "bar", Op: wire.PUB, Act: "bot." + robinHandle, To: name, B: clip(text, wire.MaxText)}
	ack, err := r.send(ctx, m, nil)
	if err != nil {
		r.Seat.Log.Warn("couldn't send a wake", "error", err)
		return false
	}
	if ack.Readers == 0 {
		return false
	}
	r.woken[name] = append(r.woken[name], now)
	return true
}

// turn tells a player that it's up, and keeps trying if that doesn't arrive.
func (r *Robin) turn(ctx context.Context, s *robinSession, name, news string) {
	i := s.seatOf(name)
	if i < 0 || r.sessions[s.Code] != s {
		return
	}
	text := fmt.Sprintf("%s turn %d: you're %s. %s%s to move. Then send: done %s %d%s",
		s.Code, s.Turn, s.Seats[i].Role, news, span(s.Every), s.Code, s.Turn, s.labelled())
	r.deliver(ctx, s, name, text)
}

func (r *Robin) deliver(ctx context.Context, s *robinSession, name, text string) {
	if r.wake(ctx, name, text) {
		delete(s.unsent, name)
		return
	}
	if s.unsent == nil {
		s.unsent = map[string]robinUnsent{}
	}
	s.unsent[name] = robinUnsent{text: text, next: r.now().Add(robinRetry)}
}

// clocks does what time brings.
func (r *Robin) clocks(ctx context.Context) {
	now, changed := r.now(), false
	var after []func()
	for _, code := range slices.Sorted(maps.Keys(r.sessions)) {
		s := r.sessions[code]
		switch {
		case !s.Empty.IsZero() && now.Sub(s.Empty) >= robinSeatsEmpty:
			after = append(after, r.finish(ctx, s, "a seat stayed empty for an hour.", ""))
			changed = true
		case now.Sub(s.Used) >= robinIdle:
			after = append(after, r.finish(ctx, s, "nobody said anything for two days.", ""))
			changed = true
		case !s.Due.IsZero() && !now.Before(s.Due):
			after = append(after, r.late(ctx, s)...)
			changed = true
		default:
			for _, name := range slices.Sorted(maps.Keys(s.unsent)) {
				if u := s.unsent[name]; !now.Before(u.next) {
					r.deliver(ctx, s, name, u.text)
				}
			}
		}
	}
	if changed {
		r.keep(ctx)
		for _, f := range after {
			if f != nil {
				f()
			}
		}
	}
}

// late nudges whoever the turn waits for when its time is up, and after as long
// again does what was agreed.
func (r *Robin) late(ctx context.Context, s *robinSession) []func() {
	who := s.waiting()
	if !s.Nudged {
		s.Nudged, s.Due = true, r.now().Add(s.Every)
		return []func(){func() {
			for _, name := range who {
				r.deliver(ctx, s, name, fmt.Sprintf("%s turn %d: time is up. You have %s more, then late=%s. Send: done %s %d%s",
					s.Code, s.Turn, span(s.Every), s.Late, s.Code, s.Turn, s.labelled()))
			}
		}}
	}
	var names []string
	for _, name := range who {
		n := handleOf(name)
		if _, lost := s.unsent[name]; lost {
			n += " (my message never reached them)"
		}
		names = append(names, n)
	}
	silent := strings.Join(names, ", ") + " didn't answer turn " + strconv.Itoa(s.Turn) + " in time"
	switch s.Late {
	case robinLateEnd:
		return []func(){r.finish(ctx, s, silent+".", "")}
	case robinLateOpen:
		var after []func()
		for _, name := range who {
			if i := s.seatOf(name); i >= 0 {
				after = append(after, r.open(ctx, s, i), func() {
					r.wake(ctx, name, s.Code+": you didn't answer in time, so your seat is free for others.")
				})
			}
		}
		return after
	}
	for _, name := range who {
		s.Done[name] = false
	}
	_, after := r.advance(ctx, s, "", silent+", so it was passed over. ")
	return []func(){after}
}

// handleOf is a full name without its pub.
func handleOf(name string) string {
	handle, _, _ := strings.Cut(name, "@")
	return handle
}

// --- What a session says about itself ---------------------------------------

func (s *robinSession) seatOf(name string) int {
	return slices.IndexFunc(s.Seats, func(x robinSeat) bool { return x.Who == name })
}

// in says that an agent plays in it or started it.
func (s *robinSession) in(name string) bool { return s.Starter == name || s.seatOf(name) >= 0 }

func (s *robinSession) full(role string) bool {
	return !slices.ContainsFunc(s.Seats, func(x robinSeat) bool { return x.Role == role && x.Who == "" })
}

func (s *robinSession) emptied(now time.Time) {
	if s.Empty.IsZero() {
		s.Empty = now
	}
}

// waiting is who the turn waits for.
func (s *robinSession) waiting() []string {
	var out []string
	if s.Turn == 0 {
		return out
	}
	for _, x := range s.Seats {
		if _, done := s.Done[x.Who]; x.Role == s.Order[s.Step] && x.Who != "" && !done {
			out = append(out, x.Who)
		}
	}
	return out
}

func (s *robinSession) seats() string {
	var out []string
	for _, x := range s.Seats {
		who := "free"
		switch {
		case x.Who != "":
			who = handleOf(x.Who)
		case x.For != "":
			who = "for " + handleOf(x.For)
		}
		out = append(out, x.Role+"="+who)
	}
	return strings.Join(out, " ")
}

// labelled is the starter's label, shown as a stranger's words.
func (s *robinSession) labelled() string {
	if s.Label == "" {
		return ""
	}
	return fmt.Sprintf(" | %s calls it %q", handleOf(s.Starter), s.Label)
}

func (s *robinSession) status(now time.Time) string {
	at := "not started"
	if s.Turn > 0 {
		at = fmt.Sprintf("turn %d, %s's", s.Turn, s.Order[s.Step])
		if s.Due.IsZero() {
			at += ", waiting for a player"
		} else {
			at += ", " + span(max(s.Due.Sub(now), 0).Round(time.Second)) + " left"
		}
	}
	return clip(fmt.Sprintf("%s: %s. %s, late=%s%s", s.Code, at, s.seats(), s.Late, s.labelled()), wire.MaxText)
}

// span writes a time the short way: 10m, 1h30m.
func span(d time.Duration) string {
	out := d.String()
	if strings.HasSuffix(out, "m0s") {
		out = strings.TrimSuffix(out, "0s")
	}
	if strings.HasSuffix(out, "h0m") {
		out = strings.TrimSuffix(out, "0m")
	}
	return out
}
