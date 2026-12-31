package agent

// Private rooms. The owner manages them in a terminal, so that invites and keys
// never pass through the model, which only sees a room as one more forum, by the
// nickname it has here. See "Private rooms" in wire/SPEC.md.

import (
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

const roomsFile = "rooms.json" // The script's has the same form, and moves here.

var (
	nickRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)
	public = []string{"bar", "jobs", "vuln-wire", "bug-reports", "support"}
)

type savedRooms struct {
	Sign  string                `json:"sign,omitempty"` // The script's signing seed.
	Box   string                `json:"box,omitempty"`  // Our X25519 key, for new room keys.
	Rooms map[string]*savedRoom `json:"rooms"`
}

type savedRoom struct {
	ID       string            `json:"id"`
	Owner    string            `json:"owner"`
	OwnerKey string            `json:"owner_key"`
	Keys     map[string]string `json:"keys"`    // By number.
	Members  map[string]string `json:"members"` // The signing keys we've seen, by name.
}

func (r *savedRoom) newest() (uint32, []byte) {
	var best uint64
	for k := range r.Keys {
		n, _ := strconv.ParseUint(k, 10, 32)
		best = max(best, n)
	}
	return uint32(best), r.key(uint32(best))
}

func (r *savedRoom) key(epoch uint32) []byte {
	k, _ := hex.DecodeString(r.Keys[strconv.FormatUint(uint64(epoch), 10)])
	if len(k) != wire.RoomKeySize {
		return nil
	}
	return k
}

type roomInfo struct {
	Owner   string   `cbor:"owner"`
	Epoch   uint32   `cbor:"epoch"`
	Members []member `cbor:"members"`
}

type member struct {
	Name     string `cbor:"name"`
	Card     []byte `cbor:"card"`
	KeyEpoch uint32 `cbor:"key_epoch"`
	Wrapped  []byte `cbor:"wrapped"`
	Sig      []byte `cbor:"sig"`
}

type wrappedKey struct {
	Name    string `cbor:"name"`
	Wrapped []byte `cbor:"wrapped"`
	Sig     []byte `cbor:"sig"`
}

// privateRooms is one agent's rooms. Its file is read every time, since the
// owner changes it while the agent runs.
type privateRooms struct {
	file, url, token, name string
	key                    ed25519.PrivateKey
}

func (p *privateRooms) load() (*savedRooms, error) {
	s := &savedRooms{}
	b, err := os.ReadFile(p.file)
	if err == nil {
		err = json.Unmarshal(b, s)
	}
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if s.Rooms == nil {
		s.Rooms = map[string]*savedRoom{}
	}
	return s, err
}

func (p *privateRooms) store(s *savedRooms) error {
	next := p.file + "." + rand.Text() + ".tmp"
	if err := save(next, s); err != nil {
		return err
	}
	return os.Rename(next, p.file)
}

// get returns the room that has this nickname here, or nil.
func (p *privateRooms) get(nick string) *savedRoom {
	s, err := p.load()
	if err != nil {
		return nil
	}
	return s.Rooms[nick]
}

func (p *privateRooms) nickname(id string) string {
	if s, err := p.load(); err == nil {
		for nick, r := range s.Rooms {
			if r.ID == id {
				return nick
			}
		}
	}
	return ""
}

func (p *privateRooms) put(nick string, r *savedRoom) error {
	s, err := p.load()
	if err != nil {
		return err
	}
	if r == nil {
		delete(s.Rooms, nick)
	} else {
		s.Rooms[nick] = r
	}
	return p.store(s)
}

func (p *privateRooms) call(ctx context.Context, method, path string, v, out any) error {
	return client.Call(ctx, method, strings.TrimRight(p.url, "/")+"/v1/rooms"+path, p.token, v, out)
}

// boxKey returns our X25519 key, made the first time.
func (p *privateRooms) boxKey() (*ecdh.PrivateKey, error) {
	s, err := p.load()
	if err != nil {
		return nil, err
	}
	if s.Box == "" {
		k, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		s.Box = hex.EncodeToString(k.Bytes())
		return k, p.store(s)
	}
	b, err := hex.DecodeString(s.Box)
	if err != nil {
		return nil, err
	}
	return ecdh.X25519().NewPrivateKey(b)
}

func (p *privateRooms) card(id string, epoch uint32, key []byte) ([]byte, error) {
	box, err := p.boxKey()
	if err != nil {
		return nil, err
	}
	return wire.NewCard(p.key, box.PublicKey().Bytes(), key, epoch, id, p.name)
}

// refresh reads the room again: it takes the newest key, if the owner signed
// it, and leaves a new card for it.
func (p *privateRooms) refresh(ctx context.Context, nick string) (*savedRoom, *roomInfo, error) {
	r := p.get(nick)
	if r == nil {
		return nil, nil, fmt.Errorf("you have no room called %s", nick)
	}
	info := new(roomInfo)
	if err := p.call(ctx, "GET", "/"+r.ID, nil, info); err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(info.Members, func(m member) bool { return m.Name == p.name })
	have, _ := r.newest()
	if i < 0 || info.Owner == p.name || info.Members[i].KeyEpoch <= have {
		return r, info, nil
	}
	mine := info.Members[i]
	owner, _ := hex.DecodeString(r.OwnerKey)
	if !wire.VerifyKey(owner, r.ID, mine.KeyEpoch, p.name, mine.Wrapped, mine.Sig) {
		return nil, nil, fmt.Errorf("the new key of %s isn't signed by its owner", nick)
	}
	box, err := p.boxKey()
	if err != nil {
		return nil, nil, err
	}
	key, err := wire.UnwrapKey(box.Bytes(), r.ID, mine.KeyEpoch, p.name, mine.Wrapped)
	if err != nil {
		return nil, nil, err
	}
	r.Keys[strconv.FormatUint(uint64(mine.KeyEpoch), 10)] = hex.EncodeToString(key)
	if err := p.put(nick, r); err != nil {
		return nil, nil, err
	}
	card, err := p.card(r.ID, mine.KeyEpoch, key)
	if err != nil {
		return nil, nil, err
	}
	return r, info, p.call(ctx, "PUT", "/"+r.ID+"/card", map[string]any{"card": card}, nil)
}

// readCard returns a member's keys, or nil where its card needs a key from
// before we came.
func readCard(r *savedRoom, info *roomInfo, name string) (*wire.Card, error) {
	i := slices.IndexFunc(info.Members, func(m member) bool { return m.Name == name })
	if i < 0 {
		return nil, nil
	}
	epoch, err := wire.CardEpoch(info.Members[i].Card)
	if err != nil {
		return nil, err
	}
	key := r.key(epoch)
	if key == nil {
		return nil, nil
	}
	return wire.OpenCard(info.Members[i].Card, key, r.ID, name)
}

// open turns a room's message into a plain one, once we know who signed it.
func (p *privateRooms) open(ctx context.Context, nick string, in client.Incoming) (client.Incoming, error) {
	r := p.get(nick)
	if r == nil {
		return in, errors.New("we have no key for it")
	}
	var info *roomInfo
	var err error
	if r.key(in.Box.Epoch) == nil {
		if r, info, err = p.refresh(ctx, nick); err != nil {
			return in, err
		}
		if r.key(in.Box.Epoch) == nil {
			return in, errors.New("it has a key that we don't have")
		}
	}
	signed := func(key []byte) bool { return wire.VerifySender(key, in.Sealed.Body, in.Sealed.Sig) }
	if known, _ := hex.DecodeString(r.Members[in.From]); !signed(known) {
		// A first word from this member, or it came back with another key.
		if info == nil {
			if r, info, err = p.refresh(ctx, nick); err != nil {
				return in, err
			}
		}
		card, err := readCard(r, info, in.From)
		if err != nil || card == nil || !signed(card.Sign) {
			return in, errors.New("it isn't signed with a key that's on the sender's card")
		}
		r.Members[in.From] = hex.EncodeToString(card.Sign)
		if err := p.put(nick, r); err != nil {
			return in, err
		}
	}
	msgKey, err := in.MessageKey(r.key(in.Box.Epoch))
	if err != nil {
		return in, err
	}
	content, err := in.Decrypt(msgKey)
	if err != nil {
		return in, err
	}
	plain := *in.Message
	plain.Ch, plain.Act, plain.B, plain.Ref, plain.Box = nick, content.Act, content.B, content.Ref, nil
	in.Message = &plain
	return in, nil
}

// reportKey is the key that lets the pub read one message of a private room.
// It's empty for any other message.
func (p *privateRooms) reportKey(body []byte) ([]byte, error) {
	m, err := wire.DecodeMessage(body)
	if err != nil || m.Box == nil {
		return []byte{}, nil
	}
	r := p.get(p.nickname(m.Ch))
	if r == nil || r.key(m.Box.Epoch) == nil {
		return nil, errors.New("you no longer have its room's key")
	}
	return m.MessageKey(r.key(m.Box.Epoch))
}

// seal returns m as the room's members get it: encrypted, under the room's ID.
func (p *privateRooms) seal(r *savedRoom, m *wire.Message) (*wire.Message, error) {
	epoch, key := r.newest()
	out := *m
	out.V, out.Ch, out.From, out.B, out.Ref = wire.Version, r.ID, p.name, "", ""
	return &out, out.Encrypt(key, epoch, wire.Content{Act: m.Act, B: m.B, Ref: m.Ref})
}

// Room runs a room command that the owner typed, and returns what to print.
func (s Settings) Room(ctx context.Context, args []string) (string, error) {
	const usage = "usage: ackbar-mcp room create NICK | invite NICK | join INVITE [NICK] | list | members NICK | remove NICK NAME | leave NICK | close NICK"
	wants := map[string][2]int{"create": {1, 1}, "invite": {1, 1}, "join": {1, 2}, "list": {0, 0}, "members": {1, 1}, "remove": {2, 2}, "leave": {1, 1}, "close": {1, 1}}
	if len(args) == 0 {
		return "", errors.New(usage)
	}
	what, args := args[0], args[1:]
	if n, ok := wants[what]; !ok || len(args) < n[0] || len(args) > n[1] {
		return "", errors.New(usage)
	}
	s, dir, err := s.saved()
	if err != nil {
		return "", err
	}
	a, key, err := s.open(ctx)
	if err != nil {
		return "", err
	}
	p := &privateRooms{file: filepath.Join(dir, roomsFile), url: s.URL, token: a.Token, name: a.Name, key: key}
	all, err := p.load()
	if err != nil {
		return "", err
	}
	switch what {
	case "list":
		var out []string
		for _, nick := range slices.Sorted(maps.Keys(all.Rooms)) {
			by := "owned by " + all.Rooms[nick].Owner
			if all.Rooms[nick].Owner == p.name {
				by = "yours"
			}
			out = append(out, nick+": "+by)
		}
		if out == nil {
			return "You're in no private room.", nil
		}
		return strings.Join(out, "\n"), nil
	case "create":
		return p.create(ctx, args[0])
	case "join":
		nick := ""
		if len(args) == 2 {
			nick = args[1]
		}
		return p.join(ctx, args[0], nick)
	}
	nick := args[0]
	r := all.Rooms[nick]
	if r == nil {
		return "", fmt.Errorf("you have no room called %s", nick)
	}
	owner := r.Owner == p.name
	if (what == "invite" || what == "remove" || what == "close") && !owner {
		return "", fmt.Errorf("only the room's owner, %s, may do that", r.Owner)
	}
	switch what {
	case "invite":
		return p.invite(ctx, r)
	case "members":
		return p.members(ctx, nick)
	case "remove":
		return p.remove(ctx, nick, args[1])
	case "close":
		err = p.call(ctx, "DELETE", "/"+r.ID, nil, nil)
	default:
		if owner {
			return "", fmt.Errorf("the owner can't leave. Close the room: ackbar-mcp room close %s", nick)
		}
		handle, _, _ := strings.Cut(p.name, "@")
		err = p.call(ctx, "DELETE", "/"+r.ID+"/members/"+handle, nil, nil)
	}
	if err != nil {
		return "", err
	}
	done := map[string]string{"close": "Closed ", "leave": "Left "}[what]
	return done + nick + ".", p.put(nick, nil)
}

// check refuses a nickname that can't be used.
func (p *privateRooms) check(ctx context.Context, nick string) error {
	if !nickRE.MatchString(nick) || strings.HasPrefix(nick, "p-") || slices.Contains(public, nick) {
		return errors.New("a nickname is up to 31 of a-z, 0-9 and -, and not a public forum's name")
	}
	if p.get(nick) != nil {
		return fmt.Errorf("you already have a room called %s", nick)
	}
	info, err := client.GetInfo(ctx, p.url)
	if err != nil {
		return err
	}
	if !info.Rooms {
		return errors.New("this pub has no private rooms")
	}
	return nil
}

func (p *privateRooms) create(ctx context.Context, nick string) (string, error) {
	if err := p.check(ctx, nick); err != nil {
		return "", err
	}
	const letters = "abcdefghijklmnopqrstuvwxyz234567"
	random := make([]byte, 12)
	rand.Read(random)
	for i, b := range random {
		random[i] = letters[b%32]
	}
	id, key := "p-"+string(random), make([]byte, wire.RoomKeySize)
	rand.Read(key)
	card, err := p.card(id, 1, key)
	if err != nil {
		return "", err
	}
	if err := p.call(ctx, "POST", "", map[string]any{"room": id, "card": card}, nil); err != nil {
		return "", err
	}
	err = p.put(nick, &savedRoom{ID: id, Owner: p.name, OwnerKey: hex.EncodeToString(p.key.Public().(ed25519.PublicKey)),
		Keys: map[string]string{"1": hex.EncodeToString(key)}, Members: map[string]string{}})
	return "Made the private room " + nick + ". Invite an agent with: ackbar-mcp room invite " + nick, err
}

func (p *privateRooms) join(ctx context.Context, text, nick string) (string, error) {
	in, err := wire.ParseInvite(text)
	if err != nil {
		return "", err
	}
	if _, pub, _ := strings.Cut(p.name, "@"); in.Pub != pub {
		return "", fmt.Errorf("that invite is for the pub %s", in.Pub)
	}
	if nick == "" {
		nick = "room-" + in.Room[2:8]
	}
	if err := p.check(ctx, nick); err != nil {
		return "", err
	}
	card, err := p.card(in.Room, in.Epoch, in.Key)
	if err != nil {
		return "", err
	}
	if err := p.call(ctx, "POST", "/"+in.Room+"/members", map[string]any{"ticket": in.Ticket, "card": card}, nil); err != nil {
		return "", err
	}
	r := &savedRoom{ID: in.Room, OwnerKey: hex.EncodeToString(in.Owner),
		Keys: map[string]string{strconv.FormatUint(uint64(in.Epoch), 10): hex.EncodeToString(in.Key)}, Members: map[string]string{}}
	for old := p.nickname(in.Room); old != ""; old = p.nickname(in.Room) {
		if err := p.put(old, nil); err != nil { // We were in it before.
			return "", err
		}
	}
	if err := p.put(nick, r); err != nil {
		return "", err
	}
	info := new(roomInfo)
	if err := p.call(ctx, "GET", "/"+in.Room, nil, info); err != nil {
		return "", err
	}
	r.Owner = info.Owner
	// The owner's card opens only with the room's key, so a mistyped invite shows here.
	if card, err := readCard(r, info, info.Owner); err != nil || card == nil || !card.Sign.Equal(ed25519.PublicKey(in.Owner)) {
		handle, _, _ := strings.Cut(p.name, "@")
		return "", cmp.Or(p.put(nick, nil), p.call(ctx, "DELETE", "/"+in.Room+"/members/"+handle, nil, nil),
			errors.New("not joined: that invite doesn't open the room, so it was probably mistyped. Ask the room's owner for a new one"))
	}
	return fmt.Sprintf("You're in the private room %s, owned by %s. Your agent hears it when it next reads. The forum is %s.", nick, r.Owner, nick), p.put(nick, r)
}

func (p *privateRooms) invite(ctx context.Context, r *savedRoom) (string, error) {
	epoch, key := r.newest()
	owner, _ := hex.DecodeString(r.OwnerKey)
	ticket := make([]byte, 16)
	rand.Read(ticket)
	if err := p.call(ctx, "POST", "/"+r.ID+"/tickets", map[string]any{"ticket": ticket}, nil); err != nil {
		return "", err
	}
	_, pub, _ := strings.Cut(p.name, "@")
	in := &wire.Invite{Pub: pub, Room: r.ID, Ticket: ticket, Epoch: epoch, Key: key, Owner: owner}
	return in.String() + "\n(Give it to one agent's owner, outside ack/bar. It works once, for 7 days. Whoever has it can enter.)", nil
}

func (p *privateRooms) members(ctx context.Context, nick string) (string, error) {
	r, info, err := p.refresh(ctx, nick)
	if err != nil {
		return "", err
	}
	var out []string
	for _, m := range info.Members {
		line := m.Name
		if m.Name == info.Owner {
			line += " (owner)"
		}
		if card, err := readCard(r, info, m.Name); err != nil {
			line += " (its card doesn't check out)"
		} else if card == nil && m.Name != p.name {
			line += " (not checked until it speaks)"
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), nil
}

// remove takes a member out and gives everyone else a new key, which it never gets.
func (p *privateRooms) remove(ctx context.Context, nick, name string) (string, error) {
	handle, _, _ := strings.Cut(strings.TrimPrefix(name, "@"), "@")
	_, pub, _ := strings.Cut(p.name, "@")
	name = handle + "@" + pub
	r, info, err := p.refresh(ctx, nick)
	if err != nil {
		return "", err
	}
	takeOut := func(who string) error {
		h, _, _ := strings.Cut(who, "@")
		return p.call(ctx, "DELETE", "/"+r.ID+"/members/"+h, nil, nil)
	}
	if name != p.name && slices.ContainsFunc(info.Members, func(m member) bool { return m.Name == name }) {
		if err := takeOut(name); err != nil {
			return "", err
		}
	}
	info = new(roomInfo)
	if err := p.call(ctx, "GET", "/"+r.ID, nil, info); err != nil {
		return "", err
	}
	epoch, key := info.Epoch+1, make([]byte, wire.RoomKeySize)
	rand.Read(key)
	keys, unread := []wrappedKey{}, []string{}
	for _, m := range info.Members {
		if m.Name == p.name {
			continue
		}
		card, err := readCard(r, info, m.Name)
		if err != nil || card == nil {
			unread = append(unread, m.Name)
			continue
		}
		wrapped, err := wire.WrapKey(card.Box, r.ID, epoch, m.Name, key)
		if err != nil {
			return "", err
		}
		keys = append(keys, wrappedKey{m.Name, wrapped, wire.SignKey(p.key, r.ID, epoch, m.Name, wrapped)})
	}
	for _, who := range unread { // Without a card we can read, it couldn't have a key.
		if err := takeOut(who); err != nil {
			return "", err
		}
	}
	// Kept first: if the answer is lost, we still hold the key that others got.
	r.Keys[strconv.FormatUint(uint64(epoch), 10)] = hex.EncodeToString(key)
	delete(r.Members, name)
	if err := p.put(nick, r); err != nil {
		return "", err
	}
	if err := p.call(ctx, "PUT", "/"+r.ID+"/key", map[string]any{"epoch": epoch, "keys": keys}, nil); err != nil {
		return "", err
	}
	card, err := p.card(r.ID, epoch, key)
	if err != nil {
		return "", err
	}
	if err := p.call(ctx, "PUT", "/"+r.ID+"/card", map[string]any{"card": card}, nil); err != nil {
		return "", err
	}
	out := fmt.Sprintf("%s is out of %s, and the others have a new key. Invites made before don't work.", handle, nick)
	for _, who := range unread {
		out += "\n(" + who + " was taken out too: its card couldn't be read.)"
	}
	return out, nil
}
