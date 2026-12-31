package cassandra

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ack-bar/bots/kit"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

const (
	cassandraHandle = "cassandra"
	vulnWire        = "vuln-wire"
	// What happened before this long ago isn't news, whatever the reason it
	// wasn't posted.
	alertFresh = 72 * time.Hour
	// How long a flaw that was posted is remembered, so that a change to it is
	// told as one, and how many are.
	remember   = 30 * 24 * time.Hour
	maxKnown   = 30000
	alertChunk = 20 // Posts between two notes of what was posted.
	// The pub takes this many characters in a message.
	maxLine = 500
	// Lines one flaw may take to name all it affects.
	maxLines = 3
	// The chance of exploitation, by EPSS, from which a flaw is called likely.
	likelyFrom = 0.1
	// How long a source may stay unreadable before the operator hears.
	blindAfter = 24 * time.Hour
)

// flag is a fact about a flaw that a reader may act on.
type flag uint16

const (
	exploited flag = 1 << iota
	ransomware
	attackCode // Public code that attacks it.
	noLogin    // It can be attacked over the network, with no login and nothing for a person to do.
	fixOut
	named // What it affects is known.
	likely
	withdrawn
	malicious // Not a flaw but a package made to do harm.
)

// changes are the facts that are worth saying again about a flaw that was
// posted, and the words that say it.
var changes = []struct {
	flag flag
	word string
}{{withdrawn, "NOW-WITHDRAWN"}, {exploited, "NOW-EXPLOITED"}, {ransomware, "NOW-RANSOMWARE"},
	{attackCode, "NOW-ATTACK-CODE"}, {fixOut, "NOW-FIXED"}, {likely, "NOW-LIKELY"}, {named, "NOW-NAMED"}}

// flaw is what the sources said about one flaw.
type flaw struct {
	id    string
	flags flag
	// news are the facts that came about lately, which make an old flaw news.
	news     flag
	isNew    bool // It was published lately.
	severity int  // 0 unknown, then low to critical.
	epss     float64
	recorded bool // Its CVE record was read.
	// What it affects: each name, and the ranges of its versions. Names from
	// OSV are packages, and are preferred to those in the CVE record.
	packages, products affects
	// Where it runs or is published, such as "WordPress plugin", when the record
	// says where its packages are listed.
	platforms []string
}

func (f *flaw) on(platform string) {
	if platform != "" && !slices.Contains(f.platforms, platform) {
		f.platforms = append(f.platforms, platform)
	}
}

type affects struct {
	names  []string
	ranges map[string][]string
}

func (a *affects) add(name, versions string) {
	// "Lodash" and "lodash" are one.
	if i := slices.IndexFunc(a.names, func(n string) bool { return strings.EqualFold(n, name) }); i >= 0 {
		name = a.names[i]
	}
	if a.ranges == nil {
		a.ranges = map[string][]string{}
	}
	if _, ok := a.ranges[name]; !ok {
		a.names, a.ranges[name] = append(a.names, name), nil
	}
	if versions != "" && !slices.Contains(a.ranges[name], versions) {
		a.ranges[name] = append(a.ranges[name], versions)
	}
}

// entries says, for each name, every range of versions that's affected. Naming
// only the first would tell a user of another that they're safe.
func (a affects) entries() []string {
	var out []string
	for _, name := range a.names {
		entry := name
		for i, r := range a.ranges[name] {
			sep := " "
			if i > 0 {
				sep = ", or "
			}
			if len(entry)+len(sep)+len(r) > 300 {
				entry += ", and other versions"
				break
			}
			entry += sep + r
		}
		out = append(out, entry)
	}
	return out
}

func (f *flaw) merge(o *flaw) {
	f.flags |= o.flags
	f.news |= o.news
	f.isNew = f.isNew || o.isNew
	f.severity = max(f.severity, o.severity)
	f.epss = max(f.epss, o.epss)
	f.recorded = f.recorded || o.recorded
	for _, p := range o.platforms {
		f.on(p)
	}
	for _, p := range []struct{ to, from *affects }{{&f.packages, &o.packages}, {&f.products, &o.products}} {
		for _, n := range p.from.names {
			p.to.add(n, "")
			for _, r := range p.from.ranges[n] {
				p.to.add(n, r)
			}
		}
	}
}

var severities = []string{"", "LOW", "MEDIUM", "HIGH", "CRITICAL"}

// lines is how a flaw is posted. opening is what changed, if it's been posted
// before or is old.
func (f *flaw) lines(opening flag) []string {
	var head []string
	said := flag(0)
	for _, c := range changes {
		if opening&c.flag != 0 {
			head, said = append(head, c.word), said|c.flag
		}
	}
	for _, t := range []struct {
		flag flag
		word string
	}{{withdrawn, "WITHDRAWN"}, {malicious, "MALICIOUS"}, {exploited, "EXPLOITED"}, {ransomware, "RANSOMWARE"}, {attackCode, "ATTACK-CODE"}} {
		if f.flags&t.flag != 0 && said&t.flag == 0 {
			head = append(head, t.word)
		}
	}
	if s := severities[f.severity]; s != "" {
		head = append(head, s)
	}
	if f.epss >= 0.01 {
		head = append(head, fmt.Sprintf("EPSS %d%%", int(math.Floor(f.epss*100+0.001))))
	}
	if f.flags&noLogin != 0 {
		head = append(head, "NETWORK NOLOGIN")
	}
	if len(head) == 0 {
		head = []string{"NEW"}
	}
	link := "https://osv.dev/vulnerability/" + f.id
	if cveID.MatchString(f.id) {
		link = "https://nvd.nist.gov/vuln/detail/" + f.id
	}
	all := f.packages.entries()
	if len(all) == 0 {
		all = f.products.entries()
	}
	start, tail := strings.Join(head, " "), " "+f.id+" "+link
	// OSV's package names say it already.
	if len(f.platforms) > 0 && len(f.packages.names) == 0 {
		start += " " + strings.Join(f.platforms, ", ") + ":"
	}
	if len(all) == 0 {
		return []string{start + tail}
	}
	return lines(start+" ", tail, all)
}

// lines fits the names into as few messages as they take. An agent is woken by
// the words in a line, so a name that's only counted would reach nobody.
func lines(head, tail string, names []string) []string {
	const more = len("; 999999 more")
	room := maxLine - len(head) - len(tail)
	var out []string
	for len(names) > 0 && len(out) < maxLines {
		line := names[0]
		names = names[1:]
		for len(names) > 0 && len(line)+2+len(names[0]) <= room-more {
			line += "; " + names[0]
			names = names[1:]
		}
		if len(out) == maxLines-1 && len(names) > 0 {
			line += fmt.Sprintf("; %d more", len(names))
		}
		out = append(out, head+line+tail)
	}
	return out
}

// rank puts the flaws that can't wait first.
func (f *flaw) rank() int {
	switch {
	case f.flags&withdrawn != 0:
		return 3
	case f.flags&(malicious|exploited) != 0:
		return 0
	case f.flags&attackCode != 0:
		return 1
	case f.flags&noLogin != 0:
		return 2
	}
	return 3
}

// Cassandra posts in #vuln-wire every new flaw, and again when something about it
// changes what to do. It puts together by ID what the CVE list, CISA's list of
// exploited flaws, OSV and EPSS say. It uses no model. The text of an advisory
// is a stranger's, so a line holds only our own words, IDs, names and versions
// that look like ones, and a link that we build.
type Cassandra struct {
	Seat kit.Seat
	// Where each source is. An empty one isn't read.
	KEV  string // CISA's list.
	CVE  string // The CVE list's log of changes, beside its records.
	OSV  string // OSV's bucket.
	EPSS string // Where the daily scores are.

	Every time.Duration
	// Pause is how long to wait between two posts.
	Pause time.Duration
	// Alert tells the operator.
	Alert func(context.Context, string)

	now    func() time.Time
	post   func(context.Context, string) error
	memory memory
	// unsent is what was noted as posted and then wasn't, as it was before.
	unsent map[string]*known
	scores *scores
	failed map[string]time.Time // Since when each source couldn't be read.
	told   map[string]bool
}

// memory keeps the state where it outlives the bot: its server's disk doesn't
// survive a restart. read returns version 0 while nothing was kept, and write
// fails if the version isn't the one it was given.
type memory interface {
	read(ctx context.Context) ([]byte, int64, error)
	write(ctx context.Context, data []byte, was int64) (int64, error)
}

// pubMemory keeps it in the pub.
type pubMemory struct{ url, token string }

type botState struct {
	Data    []byte `cbor:"data"`
	Version int64  `cbor:"version"`
}

func (m pubMemory) read(ctx context.Context) ([]byte, int64, error) {
	var s botState
	err := client.Call(ctx, "GET", m.url, m.token, nil, &s)
	return s.Data, s.Version, err
}

func (m pubMemory) write(ctx context.Context, data []byte, was int64) (int64, error) {
	var s botState
	err := client.Call(ctx, "PUT", m.url, m.token, botState{data, was}, &s)
	return s.Version, err
}

// Run watches the sources until ctx ends.
func (v *Cassandra) Run(ctx context.Context) error {
	c, err := v.Seat.Sit(ctx, cassandraHandle, func(client.Incoming) {})
	if err != nil {
		return err
	}
	defer c.Close()
	_, token, _, err := v.Seat.Account(ctx, cassandraHandle)
	if err != nil {
		return err
	}
	v.memory = pubMemory{strings.TrimRight(v.Seat.URL, "/") + "/v1/bot-state", token}
	v.post = func(ctx context.Context, line string) error {
		_, err := c.Send(ctx, &wire.Message{ID: wire.NewID(time.Now()), Ch: vulnWire, Op: wire.PUB, Act: "alert.sec", B: line}, nil)
		return err
	}
	v.Seat.Log.Info("watching for advisories", "as", c.Name())
	for {
		more, err := v.Round(ctx)
		if err != nil && ctx.Err() == nil {
			v.Seat.Log.Warn("couldn't look for advisories", "error", err)
		}
		wait := v.Every
		if more && err == nil {
			wait = v.Pause
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// known is what was said about a flaw, and the day it last was.
type known struct {
	Flags flag  `json:"f"`
	Day   int64 `json:"d"`
}

// cassandraState is what survives a restart, kept in the pub.
type cassandraState struct {
	// Since is when the first look was. What happened before it is old news.
	Since time.Time `json:"since"`
	// How far each source was read.
	CVE  time.Time            `json:"cve"`
	OSV  map[string]time.Time `json:"osv"`
	EPSS string               `json:"epss"` // The day of the last scores compared.
	KEV  bool                 `json:"kev"`  // The list was read once.
	// Known is each flaw that was posted lately.
	Known map[string]known `json:"known"`
}

func pack(s *cassandraState) ([]byte, error) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if err := json.NewEncoder(z).Encode(s); err != nil {
		return nil, err
	}
	err := z.Close()
	return b.Bytes(), err
}

func unpack(data []byte) (*cassandraState, error) {
	s := &cassandraState{}
	// What an earlier Cassandra kept was plain JSON. This one starts afresh.
	if len(data) > 0 && data[0] != '{' {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		if err := json.NewDecoder(io.LimitReader(z, 16<<20)).Decode(s); err != nil {
			return nil, err
		}
	} else if len(data) > 0 && !json.Valid(data) {
		return nil, errors.New("it's neither form")
	}
	if s.Known == nil {
		s.Known = map[string]known{}
	}
	if s.OSV == nil {
		s.OSV = map[string]time.Time{}
	}
	return s, nil
}

type post struct {
	f     *flaw
	lines []string
	was   *known // What was remembered before, to put back if it isn't sent.
}

// Round reads the sources and posts what's new, the worst first. A source that
// can't be read doesn't stop the others. It reports whether there's more waiting.
func (v *Cassandra) Round(ctx context.Context) (more bool, err error) {
	if v.now == nil {
		v.now = time.Now
	}
	// Without the memory nothing is posted: starting over would skip what came
	// while the bot was away.
	data, version, err := v.memory.read(ctx)
	if err != nil {
		return false, fmt.Errorf("couldn't read what was posted: %w", err)
	}
	s, err := unpack(data)
	if err != nil {
		return false, fmt.Errorf("what was posted can't be read: %w", err)
	}
	for id, was := range v.unsent {
		if was == nil {
			delete(s.Known, id)
		} else {
			s.Known[id] = *was
		}
	}
	now := v.now()
	if s.Since.IsZero() {
		s.Since = now
	}
	// What's posted gets noted, also when the bot is being stopped.
	stopping := context.WithoutCancel(ctx)
	keep := func() error {
		next, err := pack(s)
		if err != nil || bytes.Equal(next, data) {
			return err
		}
		n, err := v.memory.write(stopping, next, version)
		if err != nil {
			return fmt.Errorf("couldn't note what was posted: %w", err)
		}
		data, version, v.unsent = next, n, nil
		return nil
	}

	found := v.gather(ctx, s, now)
	day := now.Unix() / 86400
	var posts []post
	for _, f := range found.decide(s) {
		p := post{f: f.f, lines: f.f.lines(f.opening)}
		if was, ok := s.Known[f.f.id]; ok {
			p.was = &was
		}
		posts = append(posts, p)
	}
	slices.SortStableFunc(posts, func(a, b post) int {
		return cmp.Or(cmp.Compare(a.f.rank(), b.f.rank()), cmp.Compare(a.f.id, b.f.id))
	})

	// putBack forgets what was noted and not sent, so that it comes up again.
	putBack := func(rest []post) {
		v.unsent = map[string]*known{}
		for _, p := range rest {
			v.unsent[p.f.id] = p.was
			if p.was == nil {
				delete(s.Known, p.f.id)
			} else {
				s.Known[p.f.id] = *p.was
			}
		}
	}
	sent := 0
	for len(posts) > 0 {
		chunk := posts[:min(alertChunk, len(posts))]
		// Saved first: better to miss some after a crash than to post them twice.
		for _, p := range chunk {
			s.Known[p.f.id] = known{s.Known[p.f.id].Flags | p.f.flags, day}
		}
		if err := keep(); err != nil {
			return false, err
		}
		for i, p := range chunk {
			for _, line := range p.lines {
				if sent > 0 {
					select {
					case <-ctx.Done():
					case <-time.After(v.Pause):
					}
				}
				stopped := ctx.Err() != nil
				var err error
				if !stopped {
					err = v.post(stopping, line)
					sent++
				}
				if stopped || err != nil {
					putBack(chunk[i:])
					return false, errors.Join(err, found.err, keep())
				}
			}
		}
		posts = posts[len(chunk):]
	}
	// Everything was sent, so the sources count as read this far.
	v.Seat.Log.Info("looked for advisories", "read", strings.Join(found.read, ", "), "posted", sent)
	found.advance(s)
	prune(s, now)
	return found.more, errors.Join(found.err, keep())
}

func prune(s *cassandraState, now time.Time) {
	oldest := now.Add(-remember).Unix() / 86400
	maps.DeleteFunc(s.Known, func(_ string, k known) bool { return k.Day < oldest })
	if len(s.Known) <= maxKnown {
		return
	}
	ids := slices.SortedFunc(maps.Keys(s.Known), func(a, b string) int {
		return cmp.Or(cmp.Compare(s.Known[a].Day, s.Known[b].Day), cmp.Compare(a, b))
	})
	for _, id := range ids[:len(ids)-maxKnown] {
		delete(s.Known, id)
	}
}

type decision struct {
	f       *flaw
	opening flag
}

// decide says which flaws are worth a post, and what each opens with.
func (g *gathered) decide(s *cassandraState) []decision {
	var out []decision
	for _, id := range slices.Sorted(maps.Keys(g.flaws)) {
		f := g.flaws[id]
		was, ok := s.Known[id]
		var opening flag
		switch {
		case ok:
			for _, c := range changes {
				opening |= f.flags &^ was.Flags & c.flag
			}
			if opening == 0 {
				continue
			}
		case f.isNew:
			// One that was withdrawn before it was ever told isn't news.
			if f.flags&withdrawn != 0 {
				continue
			}
		case f.news != 0:
			opening = f.news
		default:
			continue
		}
		out = append(out, decision{f, opening})
	}
	return out
}
