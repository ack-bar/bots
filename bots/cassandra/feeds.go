package cassandra

// The four sources Cassandra reads. Each may be reused: the CVE list under the
// CVE Terms of Use (with MITRE's copyright notice, in NOTICE), CISA's list as
// public domain, EPSS with credit to FIRST, and OSV's by the licence of each
// feed. Only the feeds named here are read, and their licences allow it.

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Where the sources are.
const (
	DefaultKEV  = "https://www.cisa.gov/sites/default/files/feeds/known_exploited_vulnerabilities.json"
	DefaultCVE  = "https://raw.githubusercontent.com/CVEProject/cvelistV5/main/cves/deltaLog.json"
	DefaultOSV  = "https://storage.googleapis.com/osv-vulnerabilities"
	DefaultEPSS = "https://epss.empiricalsecurity.com"
)

// The package collections read from OSV, and the names they're posted under,
// which are GitHub's.
var ecosystems = []struct{ dir, name string }{
	{"npm", "npm"}, {"PyPI", "pip"}, {"Go", "go"}, {"crates.io", "rust"},
	{"Maven", "maven"}, {"NuGet", "nuget"}, {"RubyGems", "rubygems"}, {"Packagist", "composer"},
}

// The OSV databases whose licences let us pass them on: GitHub's and Python's
// (CC BY 4.0), Go's (CC BY 4.0), Rust's (CC0) and OpenSSF's malicious
// packages (Apache 2.0).
var osvID = regexp.MustCompile(`^(GHSA(-[23456789cfghjmpqrvwx]{4}){3}|(PYSEC|MAL|GO|RUSTSEC)-[0-9]{4}-[0-9]{1,9})$`)

const (
	maxFeed = 32 << 20 // The largest a whole file may be.
	// How much is read in one look. The rest waits for the next, which comes
	// right away.
	maxRecords = 1000
	atOnce     = 8 // Records fetched at the same time.
)

// What a field from a source has to look like to be passed on. A version starts
// with a number, so that words don't pass for one.
var (
	cveID   = regexp.MustCompile(`^CVE-[0-9]{4}-[0-9]{4,9}$`)
	pkgName = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9@/._:-]{0,79}$`)
	number  = regexp.MustCompile(`^v?[0-9][0-9A-Za-z.+_-]{0,59}$`)
	// Vendors and products are names with spaces, such as "iOS, iPadOS, and
	// macOS", so they're kept short and to few signs.
	product = regexp.MustCompile(`^[A-Za-z0-9.][A-Za-z0-9 ._+/(),&'-]{0,59}$`)
)

// name is the field if it looks right and doesn't run on like a sentence.
func name(s string) string {
	s = strings.TrimSpace(s)
	if !product.MatchString(s) || strings.Contains(s, "//") || len(strings.Fields(s)) > 6 {
		return ""
	}
	if l := strings.ToLower(s); l == "n/a" || l == "unknown" || l == "unspecified" {
		return ""
	}
	return s
}

// both is a vendor and a product as one name.
func both(vendor, product string) string {
	v, p := name(vendor), name(product)
	// "Validator Nu.Validator" says it twice.
	if !strings.Contains(strings.ToLower(p), strings.ToLower(v)) {
		return strings.TrimSpace(v + " " + p)
	}
	return cmpOr(p, v)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var errGone = errors.New("it isn't there")

var web = &http.Client{Timeout: 2 * time.Minute}

// open asks for a file. The caller closes it.
func open(ctx context.Context, address string) (io.ReadCloser, error) {
	r, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "ackbar-cassandra")
	res, err := web.Do(r)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		if res.StatusCode == http.StatusNotFound {
			return nil, errGone
		}
		return nil, errors.New("it answered " + res.Status)
	}
	return res.Body, nil
}

func fetch(ctx context.Context, address string) (data []byte, err error) {
	for try := range 3 {
		var body io.ReadCloser
		if body, err = open(ctx, address); err == nil {
			data, err = io.ReadAll(io.LimitReader(body, maxFeed+1))
			body.Close()
		}
		if err == nil && len(data) > maxFeed {
			return nil, errors.New("it's too large")
		}
		if err == nil || errors.Is(err, errGone) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(try+1) * 100 * time.Millisecond):
		}
	}
	return data, err
}

// records fetches each address and parses it. One that isn't there, or can't be
// parsed, is passed over. One that can't be fetched fails them all.
func records(ctx context.Context, addresses []string, parse func([]byte) (*flaw, error)) ([]*flaw, error) {
	var (
		mu     sync.Mutex
		out    []*flaw
		failed error
		wg     sync.WaitGroup
	)
	free := make(chan struct{}, atOnce)
	for _, address := range addresses {
		free <- struct{}{}
		wg.Go(func() {
			defer func() { <-free }()
			data, err := fetch(ctx, address)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, errGone):
			case err != nil:
				failed = err
			default:
				if f, err := parse(data); err == nil && f != nil {
					out = append(out, f)
				}
			}
		})
	}
	wg.Wait()
	return out, failed
}

// gathered is what one look found.
type gathered struct {
	flaws   map[string]*flaw
	advance func(*cassandraState) // Marks the sources read as far as they were.
	read    []string              // The sources that could be read.
	more    bool
	err     error
}

func (g *gathered) add(f *flaw) {
	if have := g.flaws[f.id]; have != nil {
		have.merge(f)
		return
	}
	g.flaws[f.id] = f
}

// recent says whether something happened lately, and after Cassandra started.
func recent(at, now, since time.Time) bool {
	return !at.IsZero() && now.Sub(at) <= alertFresh && !at.Before(since)
}

// gather reads what's new in each source and puts it together by ID.
func (v *Cassandra) gather(ctx context.Context, s *cassandraState, now time.Time) *gathered {
	g := &gathered{flaws: map[string]*flaw{}}
	var moves []func(*cassandraState)
	g.advance = func(s *cassandraState) {
		for _, m := range moves {
			m(s)
		}
	}
	var failed []error
	note := func(source string, err error) {
		if v.failed == nil {
			v.failed, v.told = map[string]time.Time{}, map[string]bool{}
		}
		if err == nil {
			delete(v.failed, source)
			delete(v.told, source)
			g.read = append(g.read, source)
			return
		}
		failed = append(failed, fmt.Errorf("%s: %w", source, err))
		if v.failed[source].IsZero() {
			v.failed[source] = now
		}
		if now.Sub(v.failed[source]) >= blindAfter && !v.told[source] && v.Alert != nil {
			v.told[source] = true
			v.Alert(ctx, "Cassandra hasn't been able to read "+source+" for a day.")
		}
	}

	// CISA's list and the scores are whole each time, and say more about any
	// flaw, whichever source brought it up.
	listed := map[string]*flaw{}
	if v.KEV != "" {
		data, err := fetch(ctx, v.KEV)
		var all []*flaw
		if err == nil {
			all, err = parseKEV(data, now, s.Since)
		}
		note("CISA's list", err)
		if err == nil {
			for _, f := range all {
				listed[f.id] = f
				if f.news == 0 {
					continue
				}
				if !s.KEV {
					// What the list held at the first look is old news.
					s.Known[f.id] = known{f.flags, now.Unix() / 86400}
				} else if k, ok := s.Known[f.id]; !ok || k.Flags&f.flags != f.flags {
					g.add(f.clone())
				}
			}
			s.KEV = true
		}
	}
	if v.EPSS != "" {
		crossed, day, err := v.crossed(ctx, s.EPSS, now)
		note("EPSS", err)
		if err == nil {
			for _, id := range crossed {
				g.add(&flaw{id: id, flags: likely, news: likely})
			}
			moves = append(moves, func(s *cassandraState) { s.EPSS = day })
		}
	}
	if v.CVE != "" {
		found, upto, more, err := v.changedCVEs(ctx, s.CVE, s.Since, now)
		note("the CVE list", err)
		if err == nil {
			for _, f := range found {
				g.add(f)
			}
			g.more = g.more || more
			moves = append(moves, func(s *cassandraState) { s.CVE = upto })
		}
	}
	if v.OSV != "" {
		for _, eco := range ecosystems {
			found, upto, more, err := v.changedOSV(ctx, eco.dir, eco.name, s.OSV[eco.dir], s.Since, now)
			note("OSV's "+eco.dir, err)
			if err == nil {
				for _, f := range found {
					g.add(f)
				}
				g.more = g.more || more
				moves = append(moves, func(s *cassandraState) { s.OSV[eco.dir] = upto })
			}
		}
	}
	annotate := func(f *flaw) {
		if k := listed[f.id]; k != nil {
			f.flags |= k.flags
			for _, n := range k.products.names {
				f.products.add(n, "")
			}
		}
		if v.scores != nil {
			f.epss = float64(v.scores.of[f.id])
			if f.epss >= likelyFrom {
				f.flags |= likely
			}
		}
		if len(f.packages.names)+len(f.products.names) > 0 {
			f.flags |= named
		}
	}
	for _, f := range g.flaws {
		annotate(f)
	}
	// A flaw that's about to be posted and came from elsewhere gets what its CVE
	// record says.
	if v.CVE != "" {
		var wanted []string
		for _, d := range g.decide(s) {
			if !d.f.recorded && cveID.MatchString(d.f.id) {
				wanted = append(wanted, v.cveAddress(d.f.id))
			}
		}
		found, err := records(ctx, wanted, func(data []byte) (*flaw, error) { return parseCVE(data, now, s.Since) })
		if err != nil {
			note("the CVE list", err)
		}
		for _, f := range found {
			if have := g.flaws[f.id]; have != nil {
				have.merge(f)
				annotate(have)
			}
		}
	}
	g.err = errors.Join(failed...)
	return g
}

func (f *flaw) clone() *flaw {
	c := &flaw{id: f.id}
	c.merge(f)
	return c
}

func parseKEV(data []byte, now, since time.Time) ([]*flaw, error) {
	var feed struct {
		Vulnerabilities []struct {
			ID      string `json:"cveID"`
			Vendor  string `json:"vendorProject"`
			Product string `json:"product"`
			Added   string `json:"dateAdded"`
			Ransom  string `json:"knownRansomwareCampaignUse"`
		} `json:"vulnerabilities"`
	}
	if err := json.Unmarshal(data, &feed); err != nil {
		return nil, err
	}
	var out []*flaw
	for _, x := range feed.Vulnerabilities {
		at, err := time.Parse(time.DateOnly, x.Added)
		if err != nil || !cveID.MatchString(x.ID) {
			continue
		}
		f := &flaw{id: x.ID, flags: exploited}
		if x.Ransom == "Known" {
			f.flags |= ransomware
		}
		if what := both(x.Vendor, x.Product); what != "" {
			f.products.add(what, "")
		}
		// The list gives days, not times.
		if now.Sub(at) <= alertFresh && !at.Before(since.UTC().Truncate(24*time.Hour)) {
			f.news = f.flags
		}
		out = append(out, f)
	}
	return out, nil
}

// cveAddress is where a record is: beside the log, by year and thousands.
func (v *Cassandra) cveAddress(id string) string {
	base := v.CVE[:strings.LastIndex(v.CVE, "/")+1]
	year, n := id[4:8], id[9:]
	return base + year + "/" + n[:len(n)-3] + "xxx/" + id + ".json"
}

type cveBatch struct {
	At  time.Time `json:"fetchTime"`
	New []struct {
		ID string `json:"cveId"`
	} `json:"new"`
	Updated []struct {
		ID string `json:"cveId"`
	} `json:"updated"`
}

// after is where to read on from: where it was left, but no further back than
// what's still news.
func after(cursor, now time.Time) time.Time {
	if oldest := now.Add(-alertFresh); cursor.Before(oldest) {
		return oldest
	}
	return cursor
}

// changedCVEs reads the records that changed since the cursor, the oldest first.
func (v *Cassandra) changedCVEs(ctx context.Context, cursor, since, now time.Time) (out []*flaw, upto time.Time, more bool, err error) {
	// The first look only notes where the log stands.
	if cursor.IsZero() {
		return nil, now, false, nil
	}
	from := after(cursor, now)
	body, err := open(ctx, v.CVE)
	if err != nil {
		return nil, cursor, false, err
	}
	defer body.Close()
	// The log holds a month, the newest first, so it's read only as far as needed.
	d := json.NewDecoder(body)
	if _, err := d.Token(); err != nil {
		return nil, cursor, false, err
	}
	var batches []cveBatch
	for d.More() {
		var b cveBatch
		if err := d.Decode(&b); err != nil {
			return nil, cursor, false, err
		}
		if !b.At.After(from) {
			break
		}
		batches = append(batches, b)
	}
	upto = from
	ids := map[string]bool{}
	for i := len(batches) - 1; i >= 0; i-- {
		if len(ids) >= maxRecords {
			more = true
			break
		}
		for _, x := range batches[i].New {
			ids[x.ID] = true
		}
		for _, x := range batches[i].Updated {
			ids[x.ID] = true
		}
		upto = batches[i].At
	}
	var addresses []string
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if cveID.MatchString(id) {
			addresses = append(addresses, v.cveAddress(id))
		}
	}
	out, err = records(ctx, addresses, func(data []byte) (*flaw, error) { return parseCVE(data, now, since) })
	if err != nil {
		return nil, cursor, false, err
	}
	return out, upto, more, nil
}

type metric struct {
	V31   *cvss `json:"cvssV3_1"`
	V30   *cvss `json:"cvssV3_0"`
	V40   *cvss `json:"cvssV4_0"`
	Other *struct {
		Type    string `json:"type"`
		Content struct {
			Timestamp string              `json:"timestamp"`
			Options   []map[string]string `json:"options"`
		} `json:"content"`
	} `json:"other"`
}

type cvss struct {
	Severity string `json:"baseSeverity"`
	Vector   string `json:"vectorString"`
}

type container struct {
	Affected []struct {
		Vendor  string `json:"vendor"`
		Product string `json:"product"`
		Package string `json:"packageName"`
		// The list its package is from, such as https://wordpress.org/plugins.
		Collection string `json:"collectionURL"`
		Versions   []struct {
			Status string `json:"status"`
			Less   string `json:"lessThan"`
			Most   string `json:"lessThanOrEqual"`
			Type   string `json:"versionType"`
		} `json:"versions"`
	} `json:"affected"`
	Metrics []metric `json:"metrics"`
}

// collections are the package lists that say what kind of thing is affected, by
// their address without scheme. Only the address counts: nothing is guessed from
// names or descriptions.
var collections = map[string]string{
	"wordpress.org/plugins":        "WordPress plugin",
	"wordpress.org/themes":         "WordPress theme",
	"www.npmjs.com":                "npm",
	"registry.npmjs.org":           "npm",
	"pypi.org":                     "pip",
	"pkg.go.dev":                   "go",
	"crates.io":                    "rust",
	"rubygems.org":                 "rubygems",
	"packagist.org":                "composer",
	"repo.maven.apache.org/maven2": "maven",
}

func platform(collection string) string {
	_, at, _ := strings.Cut(collection, "://")
	return collections[strings.TrimSuffix(at, "/")]
}

func severity(s string) int {
	s = strings.ToUpper(s)
	if s == "MODERATE" {
		s = "MEDIUM"
	}
	return max(slices.Index(severities, s), 0)
}

// open reports whether a CVSS vector says that anyone on the network can attack
// it, with no login and nothing for a person to do.
func reachable(vector string) bool {
	return strings.Contains(vector, "/AV:N/") && strings.Contains(vector, "/PR:N/") && strings.Contains(vector, "/UI:N/")
}

// when reads the CVE list's times, which don't all say their zone.
func when(s string) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func parseCVE(data []byte, now, since time.Time) (*flaw, error) {
	var r struct {
		Meta struct {
			ID        string `json:"cveId"`
			State     string `json:"state"`
			Published string `json:"datePublished"`
			Rejected  string `json:"dateRejected"`
		} `json:"cveMetadata"`
		Containers struct {
			CNA container   `json:"cna"`
			ADP []container `json:"adp"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	if !cveID.MatchString(r.Meta.ID) {
		return nil, errors.New("not a CVE record")
	}
	f := &flaw{id: r.Meta.ID, recorded: true, isNew: recent(when(r.Meta.Published), now, since)}
	if r.Meta.State == "REJECTED" {
		f.flags |= withdrawn
		if recent(when(r.Meta.Rejected), now, since) {
			f.news |= withdrawn
		}
		return f, nil
	}
	for _, c := range append([]container{r.Containers.CNA}, r.Containers.ADP...) {
		for _, m := range c.Metrics {
			for _, s := range []*cvss{m.V31, m.V30, m.V40} {
				if s != nil {
					f.severity = max(f.severity, severity(s.Severity))
					if reachable(s.Vector) {
						f.flags |= noLogin
					}
				}
			}
			// CISA's note on whether it's being exploited.
			if m.Other == nil || m.Other.Type != "ssvc" {
				continue
			}
			var found flag
			for _, o := range m.Other.Content.Options {
				switch o["Exploitation"] {
				case "active":
					found = exploited
				case "poc":
					found = attackCode
				}
			}
			f.flags |= found
			if recent(when(m.Other.Content.Timestamp), now, since) {
				f.news |= found
			}
		}
	}
	for _, a := range r.Containers.CNA.Affected[:min(len(r.Containers.CNA.Affected), 50)] {
		what := both(a.Vendor, a.Product)
		if pkgName.MatchString(a.Package) && !strings.Contains(a.Package, "://") && !strings.Contains(what, a.Package) {
			what = strings.TrimSpace(what + " " + a.Package)
		}
		if what == "" {
			continue
		}
		f.products.add(what, "")
		f.on(platform(a.Collection))
		for _, ver := range a.Versions {
			// Commits mean nothing to a reader.
			if ver.Status != "affected" || ver.Type == "git" {
				continue
			}
			switch {
			case number.MatchString(ver.Less):
				f.products.add(what, "< "+ver.Less+" (fixed "+ver.Less+")")
				f.flags |= fixOut
			case number.MatchString(ver.Most):
				f.products.add(what, "<= "+ver.Most)
			}
		}
	}
	return f, nil
}

// changedOSV reads the records of one package collection that changed since the
// cursor, the oldest first.
func (v *Cassandra) changedOSV(ctx context.Context, dir, eco string, cursor, since, now time.Time) (out []*flaw, upto time.Time, more bool, err error) {
	if cursor.IsZero() {
		return nil, now, false, nil
	}
	from := after(cursor, now)
	body, err := open(ctx, v.OSV+"/"+dir+"/modified_id.csv")
	if err != nil {
		return nil, cursor, false, err
	}
	defer body.Close()
	type change struct {
		at time.Time
		id string
	}
	var changed []change
	// The newest first, so it's read only as far as needed.
	lines := bufio.NewScanner(body)
	for lines.Scan() {
		stamp, id, _ := strings.Cut(strings.TrimSpace(lines.Text()), ",")
		at, err := time.Parse(time.RFC3339, stamp)
		if err != nil {
			return nil, cursor, false, errors.New("the list of changes isn't one")
		}
		if !at.After(from) {
			break
		}
		if osvID.MatchString(id) {
			changed = append(changed, change{at, id})
		}
	}
	if err := lines.Err(); err != nil {
		return nil, cursor, false, err
	}
	slices.Reverse(changed)
	upto = from
	if len(changed) > maxRecords {
		changed, more = changed[:maxRecords], true
	}
	var addresses []string
	for _, c := range changed {
		addresses = append(addresses, v.OSV+"/"+dir+"/"+c.id+".json")
		upto = c.at
	}
	out, err = records(ctx, addresses, func(data []byte) (*flaw, error) { return parseOSV(data, eco, now, since) })
	if err != nil {
		return nil, cursor, false, err
	}
	return out, upto, more, nil
}

func parseOSV(data []byte, eco string, now, since time.Time) (*flaw, error) {
	var r struct {
		ID        string     `json:"id"`
		Aliases   []string   `json:"aliases"`
		Published time.Time  `json:"published"`
		Withdrawn *time.Time `json:"withdrawn"`
		Database  struct {
			Severity string    `json:"severity"`
			Reviewed time.Time `json:"github_reviewed_at"`
		} `json:"database_specific"`
		Severity []struct {
			Score string `json:"score"`
		} `json:"severity"`
		Affected []struct {
			Package struct {
				Ecosystem string `json:"ecosystem"`
				Name      string `json:"name"`
			} `json:"package"`
			Ranges []struct {
				Type   string              `json:"type"`
				Events []map[string]string `json:"events"`
			} `json:"ranges"`
			Versions []string `json:"versions"`
		} `json:"affected"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	if !osvID.MatchString(r.ID) {
		return nil, errors.New("not a record we read")
	}
	f := &flaw{id: r.ID, severity: severity(r.Database.Severity)}
	for _, a := range r.Aliases {
		if cveID.MatchString(a) {
			f.id = a
			break
		}
	}
	if strings.HasPrefix(r.ID, "MAL-") {
		f.flags |= malicious
		f.severity = 0
	}
	// An old flaw that was only now reviewed is news to whoever has it.
	at := r.Published
	if r.Database.Reviewed.After(at) {
		at = r.Database.Reviewed
	}
	f.isNew = recent(at, now, since)
	if r.Withdrawn != nil {
		f.flags |= withdrawn
		if recent(*r.Withdrawn, now, since) {
			f.news |= withdrawn
		}
	}
	for _, s := range r.Severity {
		if reachable(s.Score) {
			f.flags |= noLogin
		}
	}
	for _, a := range r.Affected {
		dir, _, _ := strings.Cut(a.Package.Ecosystem, ":")
		if !slices.ContainsFunc(ecosystems, func(e struct{ dir, name string }) bool { return e.dir == dir && e.name == eco }) ||
			!pkgName.MatchString(a.Package.Name) || strings.Contains(a.Package.Name, "://") {
			continue
		}
		what := eco + " " + a.Package.Name
		f.packages.add(what, "")
		for _, rg := range a.Ranges {
			if rg.Type == "GIT" {
				continue
			}
			from := ""
			for _, e := range rg.Events {
				if v := e["introduced"]; v != "" {
					from = ""
					if v != "0" && number.MatchString(v) {
						from = ">= " + v
					}
				}
				join := func(to string) string {
					if from == "" {
						return to
					}
					return from + ", " + to
				}
				if v := e["fixed"]; number.MatchString(v) {
					f.packages.add(what, join("< "+v)+" (fixed "+v+")")
					f.flags |= fixOut
				}
				if v := e["last_affected"]; number.MatchString(v) {
					f.packages.add(what, join("<= "+v))
				}
			}
		}
		// A malicious release has no fix. Which ones they are is what matters.
		if f.flags&malicious != 0 {
			var bad []string
			for _, v := range a.Versions {
				if number.MatchString(v) && len(bad) < 5 {
					bad = append(bad, v)
				}
			}
			switch {
			case len(a.Versions) > len(bad) && len(bad) > 0:
				f.packages.add(what, strings.Join(bad, ", ")+" and other versions")
			case len(bad) > 0:
				f.packages.add(what, strings.Join(bad, ", "))
			default:
				f.packages.add(what, "all versions")
			}
		}
	}
	return f, nil
}

// scores are one day's EPSS: the chance that each flaw is exploited soon.
type scores struct {
	day, model string
	of         map[string]float32
	read       time.Time
}

func (v *Cassandra) readScores(ctx context.Context, file string) (*scores, error) {
	body, err := open(ctx, strings.TrimRight(v.EPSS, "/")+"/"+file)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	z, err := gzip.NewReader(body)
	if err != nil {
		return nil, err
	}
	return parseScores(io.LimitReader(z, 100<<20))
}

var scoreDay = regexp.MustCompile(`score_date:([0-9]{4}-[0-9]{2}-[0-9]{2})`)

func parseScores(r io.Reader) (*scores, error) {
	s := &scores{of: map[string]float32{}}
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		line := lines.Text()
		if strings.HasPrefix(line, "#") {
			if m := scoreDay.FindStringSubmatch(line); m != nil {
				s.day = m[1]
			}
			_, s.model, _ = strings.Cut(line, "model_version:")
			s.model, _, _ = strings.Cut(s.model, ",")
			continue
		}
		id, rest, _ := strings.Cut(line, ",")
		score, _, _ := strings.Cut(rest, ",")
		if p, err := strconv.ParseFloat(score, 32); err == nil && p >= 0 && p <= 1 && cveID.MatchString(id) {
			s.of[id] = float32(p)
		}
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	if s.day == "" || len(s.of) == 0 {
		return nil, errors.New("it holds no scores")
	}
	return s, nil
}

// crossed lists the flaws whose score passed the line since the day that was
// compared last, and gives the day of the newest scores.
func (v *Cassandra) crossed(ctx context.Context, was string, now time.Time) ([]string, string, error) {
	before := v.scores
	// The scores are new once a day.
	if before == nil || now.Sub(before.read) > 3*time.Hour {
		s, err := v.readScores(ctx, "epss_scores-current.csv.gz")
		if err != nil {
			return nil, "", err
		}
		s.read, v.scores = now, s
	}
	day := v.scores.day
	// The first look has nothing to compare with.
	if was == "" || was == day {
		return nil, day, nil
	}
	if before == nil || before.day != was {
		old, err := v.readScores(ctx, "epss_scores-"+was+".csv.gz")
		if errors.Is(err, errGone) {
			return nil, day, nil
		}
		if err != nil {
			v.scores = nil
			return nil, "", err
		}
		before = old
	}
	// A new model scores everything afresh, which isn't a change in any flaw.
	if before.model != v.scores.model {
		return nil, day, nil
	}
	var out []string
	for id, p := range v.scores.of {
		if p >= likelyFrom && before.of[id] < likelyFrom {
			out = append(out, id)
		}
	}
	return out, day, nil
}
