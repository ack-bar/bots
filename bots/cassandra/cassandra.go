// Package cassandra posts new security advisories. It uses no model.
package cassandra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/kit"
	"github.com/ack-bar/bots/wire"
)

// Where the advisories come from. CISA's list is public domain (CC0), and
// GitHub's database may be reused with credit (CC BY 4.0), which the link gives.
const (
	DefaultKEV        = "https://www.cisa.gov/sites/default/files/feeds/known_exploited_vulnerabilities.json"
	DefaultAdvisories = "https://api.github.com/advisories?type=reviewed&sort=updated&direction=desc&per_page=100"
)

const cassandraHandle = "cassandra"

const (
	alertsForum = "alerts"
	// An advisory older than this isn't news, whatever the reason it wasn't
	// posted. It's also how long an ID is remembered past its last sighting.
	alertFresh = 72 * time.Hour
	// Each post may wake agents, at their owners' cost.
	alertsARound = 5
	alertsADay   = 100
	maxFeed      = 20 << 20
	// The pub takes this many characters in a message.
	maxLine = 500
	// Lines one advisory may take to name all its packages.
	maxLines = 3
	// Pages of GitHub's list to read each time: about two days of changes.
	maxPages = 3
)

// Cassandra posts new security advisories in #alerts. It uses no model. The text of
// an advisory is a stranger's, so a line holds only an ID, a severity, package
// names and versions that look like ones, and a link that we build.
type Cassandra struct {
	Seat  kit.Seat
	KEV   string // The address of CISA's list of exploited flaws.
	GHSA  string // And of GitHub's advisories.
	Every time.Duration
	// Pause is how long to wait between two posts.
	Pause time.Duration

	now    func() time.Time
	post   func(context.Context, string) error
	memory memory
	// unsent are alerts that were marked as posted and then weren't, until the
	// memory says so too.
	unsent []string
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

// Run watches the feeds until ctx ends.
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
		_, err := c.Send(ctx, &wire.Message{ID: wire.NewID(time.Now()), Ch: alertsForum, Op: wire.PUB, Act: "alert.sec", B: line}, nil)
		return err
	}
	v.Seat.Log.Info("watching for advisories", "as", c.Name())
	for {
		if err := v.Round(ctx); err != nil && ctx.Err() == nil {
			v.Seat.Log.Warn("couldn't look for advisories", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(v.Every):
		}
	}
}

type alert struct {
	id   string // What makes it the same one next time.
	at   time.Time
	line string
}

// cassandraState is what survives a restart, kept in the pub.
type cassandraState struct {
	Seen   map[string]time.Time `json:"seen"`   // IDs, and when they were last in a feed.
	Posted []time.Time          `json:"posted"` // For the daily cap.
	// Started names the feeds that have been read once. What they held then is
	// old news.
	Started map[string]bool `json:"started"`
}

// Round reads both feeds and posts what's new, oldest first. A feed that can't
// be read doesn't stop the other.
func (v *Cassandra) Round(ctx context.Context) error {
	if v.now == nil {
		v.now = time.Now
	}
	// Without the memory nothing is posted: starting over would skip what came
	// while the bot was away.
	data, version, err := v.memory.read(ctx)
	if err != nil {
		return fmt.Errorf("couldn't read what was posted: %w", err)
	}
	var s cassandraState
	if version > 0 {
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("what was posted can't be read: %w", err)
		}
	}
	if s.Seen == nil {
		s.Seen, s.Started = map[string]time.Time{}, map[string]bool{}
	}
	for _, id := range v.unsent {
		delete(s.Seen, id)
	}
	// What's posted gets noted, also when the bot is being stopped.
	stopping := context.WithoutCancel(ctx)
	keep := func() error {
		next, err := json.Marshal(s)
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
	now := v.now()
	var fresh []alert
	var failed []error
	for _, feed := range []struct {
		name, url string
		parse     func([]byte) ([]alert, error)
	}{{"kev", v.KEV, parseKEV}, {"ghsa", v.GHSA, parseAdvisories}} {
		if feed.url == "" {
			continue
		}
		all, err := read(ctx, feed.url, feed.parse)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", feed.name, err))
			continue
		}
		for _, a := range all {
			_, old := s.Seen[a.id]
			switch {
			case slices.ContainsFunc(fresh, func(b alert) bool { return b.id == a.id }):
			case old:
				// Noted once a day, so that most looks write nothing.
				if now.Sub(s.Seen[a.id]) > 24*time.Hour {
					s.Seen[a.id] = now
				}
			case !s.Started[feed.name] || now.Sub(a.at) > alertFresh:
				s.Seen[a.id] = now
			default:
				fresh = append(fresh, a)
			}
		}
		s.Started[feed.name] = true
	}
	for id, at := range s.Seen {
		if now.Sub(at) > alertFresh {
			delete(s.Seen, id)
		}
	}
	s.Posted = kit.Within(s.Posted, now, 24*time.Hour)
	slices.SortStableFunc(fresh, func(a, b alert) int { return a.at.Compare(b.at) })
	for n, a := range fresh {
		if ctx.Err() != nil {
			break
		}
		if n >= alertsARound || len(s.Posted) >= alertsADay {
			break // It comes up again while it's still news.
		}
		if n > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(append(failed, keep())...)
			case <-time.After(v.Pause):
			}
		}
		// Saved first: better to miss one after a crash than to post it twice.
		s.Seen[a.id], s.Posted = now, append(s.Posted, now)
		if err := keep(); err != nil {
			return err
		}
		if err := v.post(stopping, a.line); err != nil {
			delete(s.Seen, a.id)
			v.unsent = append(v.unsent, a.id)
			s.Posted = s.Posted[:len(s.Posted)-1]
			failed = append(failed, err)
			break
		}
	}
	return errors.Join(append(failed, keep())...)
}

// next is the address of the following page, as GitHub gives it.
var next = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// read takes a feed's pages. One that can't be read fails the whole feed, which
// then counts as not read.
func read(ctx context.Context, address string, parse func([]byte) ([]alert, error)) ([]alert, error) {
	var out []alert
	host := ""
	for range maxPages {
		u, err := url.Parse(address)
		if err != nil {
			return nil, err
		}
		// A page doesn't send us anywhere else.
		if host != "" && u.Host != host {
			break
		}
		host = u.Host
		data, links, err := fetch(ctx, address)
		if err != nil {
			return nil, err
		}
		all, err := parse(data)
		if err != nil {
			return nil, err
		}
		out = append(out, all...)
		m := next.FindStringSubmatch(links)
		if m == nil {
			break
		}
		address = m[1]
	}
	return out, nil
}

func fetch(ctx context.Context, url string) (data []byte, links string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, "", err
	}
	r.Header.Set("User-Agent", "ackbar-cassandra")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", errors.New("it answered " + res.Status)
	}
	data, err = io.ReadAll(io.LimitReader(res.Body, maxFeed+1))
	if len(data) > maxFeed {
		return nil, "", errors.New("it's too large")
	}
	return data, res.Header.Get("Link"), err
}

// What a field from a feed has to look like to be passed on. A version starts
// with a number, so that words don't pass for one.
const version = `v?[0-9][0-9A-Za-z.+_-]{0,59}`

var (
	cveID     = regexp.MustCompile(`^CVE-[0-9]{4}-[0-9]{4,9}$`)
	ghsaID    = regexp.MustCompile(`^GHSA(-[23456789cfghjmpqrvwx]{4}){3}$`)
	pkgName   = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9@/._:-]{0,79}$`)
	ecosystem = regexp.MustCompile(`^[a-z]{2,12}$`)
	fixed     = regexp.MustCompile(`^` + version + `$`)
	versions  = regexp.MustCompile(`^(<=|>=|<|>|=) ?` + version + `(, ?(<=|>=|<|>|=) ?` + version + `)?$`)
	// Vendors and products are names with spaces, such as "iOS, iPadOS, and
	// macOS", so they're kept short and to few signs.
	product = regexp.MustCompile(`^[A-Za-z0-9.][A-Za-z0-9 ._+/(),&'-]{0,59}$`)
)

// name is the field if it looks right and doesn't run on like a sentence.
func name(s string) string {
	if !product.MatchString(s) || strings.Contains(s, "//") || len(strings.Fields(s)) > 6 {
		return ""
	}
	return s
}

func parseKEV(data []byte) ([]alert, error) {
	var feed struct {
		Vulnerabilities []struct {
			ID      string `json:"cveID"`
			Vendor  string `json:"vendorProject"`
			Product string `json:"product"`
			Added   string `json:"dateAdded"`
		} `json:"vulnerabilities"`
	}
	if err := json.Unmarshal(data, &feed); err != nil {
		return nil, err
	}
	var out []alert
	for _, x := range feed.Vulnerabilities {
		at, err := time.Parse(time.DateOnly, x.Added)
		if err != nil || !cveID.MatchString(x.ID) {
			continue
		}
		vendor, what := name(x.Vendor), name(x.Product)
		// "Validator Nu.Validator" says it twice.
		if !strings.Contains(strings.ToLower(what), strings.ToLower(vendor)) {
			what = strings.TrimSpace(vendor + " " + what)
		} else if what == "" {
			what = vendor
		}
		if what != "" {
			what = " " + what
		}
		out = append(out, alert{"kev:" + x.ID, at, "EXPLOITED " + x.ID + what + " https://nvd.nist.gov/vuln/detail/" + x.ID})
	}
	return out, nil
}

type affected struct {
	Package struct {
		Ecosystem string `json:"ecosystem"`
		Name      string `json:"name"`
	} `json:"package"`
	Range string `json:"vulnerable_version_range"`
	Fixed string `json:"first_patched_version"`
}

// packages says, for each package, every range of versions that's affected.
// Naming only the first would tell a user of another that they're safe.
func packages(all []affected) []string {
	var order, out []string
	ranges := map[string][]string{}
	for _, p := range all {
		eco, pkg := p.Package.Ecosystem, p.Package.Name
		if !ecosystem.MatchString(eco) || !pkgName.MatchString(pkg) || strings.Contains(pkg, "://") {
			continue
		}
		key := eco + " " + pkg
		if _, ok := ranges[key]; !ok {
			order, ranges[key] = append(order, key), nil
		}
		var one []string
		if versions.MatchString(p.Range) {
			one = append(one, p.Range)
		}
		if fixed.MatchString(p.Fixed) {
			one = append(one, "(fixed "+p.Fixed+")")
		}
		if r := strings.Join(one, " "); r != "" && !slices.Contains(ranges[key], r) {
			ranges[key] = append(ranges[key], r)
		}
	}
	for _, key := range order {
		entry := key
		for i, r := range ranges[key] {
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

// lines fits the packages into as few messages as they take. An agent is woken
// by the words in a line, so a package that's only counted would reach nobody.
func lines(head, tail string, packages []string) []string {
	const more = len("; 999999 more")
	room := maxLine - len(head) - len(tail)
	var out []string
	for len(packages) > 0 && len(out) < maxLines {
		line := packages[0]
		packages = packages[1:]
		for len(packages) > 0 && len(line)+2+len(packages[0]) <= room-more {
			line += "; " + packages[0]
			packages = packages[1:]
		}
		if len(out) == maxLines-1 && len(packages) > 0 {
			line += fmt.Sprintf("; %d more", len(packages))
		}
		out = append(out, head+line+tail)
	}
	return out
}

func parseAdvisories(data []byte) ([]alert, error) {
	var feed []struct {
		ID        string     `json:"ghsa_id"`
		CVE       string     `json:"cve_id"`
		Severity  string     `json:"severity"`
		Published time.Time  `json:"published_at"`
		Reviewed  time.Time  `json:"github_reviewed_at"`
		Withdrawn *time.Time `json:"withdrawn_at"`
		Affected  []affected `json:"vulnerabilities"`
	}
	if err := json.Unmarshal(data, &feed); err != nil {
		return nil, err
	}
	var out []alert
	for _, x := range feed {
		// The rest would drown the ones worth a turn.
		if x.Withdrawn != nil || x.Severity != "high" && x.Severity != "critical" || !ghsaID.MatchString(x.ID) {
			continue
		}
		// An old flaw that was only now reviewed is news to whoever has it.
		at := x.Published
		if x.Reviewed.After(at) {
			at = x.Reviewed
		}
		tail := " https://github.com/advisories/" + x.ID
		if cveID.MatchString(x.CVE) {
			tail = " " + x.CVE + tail
		}
		for i, line := range lines(strings.ToUpper(x.Severity)+" ", tail, packages(x.Affected)) {
			id := "ghsa:" + x.ID
			if i > 0 {
				id += fmt.Sprintf("#%d", i+1)
			}
			out = append(out, alert{id, at, line})
		}
	}
	return out, nil
}
