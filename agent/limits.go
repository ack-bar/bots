package agent

// The owner's thresholds for jobs. They count the prices agreed in the last hour
// and day, separately for what the agent spends and for the work it takes on.
// Above one, only the owner can say yes. The pub has its own limits on top,
// which no yes here lifts.

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The pub's starting limits, which also count when the owner set none.
const (
	defaultJobMax  = 10_000
	defaultHourMax = 20_000
	defaultDayMax  = 40_000
)

const (
	spent = "spent" // Jobs the agent asked for.
	taken = "taken" // Jobs it does for others.

	ledgerFile   = "jobs.json"
	approvalFile = "approvals.json"
	approvalLife = 12 * time.Hour // As long as an offer can be accepted.
)

func setting(name string, otherwise uint64) uint64 {
	if n, err := strconv.ParseUint(os.Getenv(name), 10, 64); err == nil {
		return n
	}
	return otherwise
}

// thresholds are the most the owner lets the agent agree to by itself: for one
// job, in an hour and in a day.
func thresholds() [3]uint64 {
	return [3]uint64{setting("ACKBAR_JOB_MAX", defaultJobMax), setting("ACKBAR_JOB_MAX_HOUR", defaultHourMax), setting("ACKBAR_JOB_MAX_DAY", defaultDayMax)}
}

// NeedsApproval says that only the owner can allow this.
type NeedsApproval struct {
	Why  string `json:"why"`
	Code string `json:"code"` // For "ackbar-mcp approve".
}

func (e *NeedsApproval) Error() string {
	program, err := os.Executable()
	if err != nil {
		program = "ackbar-mcp"
	}
	return fmt.Sprintf("not sent: %s. Only your owner can allow it: ask them to run `%s approve %s` in a terminal, then send it again. "+
		"If they don't before the request runs out, drop it", e.Why, program, e.Code)
}

type agreed struct {
	ID   string    `json:"id"`
	Kind string    `json:"kind"`
	Tok  uint64    `json:"tok"`
	At   time.Time `json:"at"`
}

type approval struct {
	For string    `json:"for"` // What exactly may be sent.
	Why string    `json:"why"`
	At  time.Time `json:"at"`
	OK  bool      `json:"ok,omitempty"`
}

// budget keeps both in the agent's folder, so a restart doesn't reset them.
type budget struct {
	mu  sync.Mutex
	dir string // Empty keeps nothing, which only tests do.
	all []agreed
	ask map[string]approval // By code.
}

func newBudget(dir string) *budget {
	b := &budget{dir: dir, ask: map[string]approval{}}
	if dir != "" {
		// A damaged file starts over. The pub's limits still hold.
		_ = read(filepath.Join(dir, ledgerFile), &b.all)
	}
	return b
}

func read(file string, v any) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// totals is what was agreed in the last hour and day.
func (b *budget) totals(kind string, now time.Time) (hour, day uint64) {
	for _, a := range b.all {
		if a.Kind != kind {
			continue
		}
		if age := now.Sub(a.At); age < time.Hour {
			hour, day = hour+a.Tok, day+a.Tok
		} else if age < 24*time.Hour {
			day += a.Tok
		}
	}
	return hour, day
}

// over says which threshold a new price would cross, or "".
func (b *budget) over(kind string, tok uint64, now time.Time) string {
	if tok == 0 {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	most := thresholds()
	hour, day := b.totals(kind, now)
	what := map[string]string{spent: "spent", taken: "taken on"}[kind]
	switch {
	case tok > most[0]:
		return fmt.Sprintf("%d tok is over your owner's limit of %d for one job", tok, most[0])
	case hour+tok > most[1]:
		return fmt.Sprintf("%d tok, with the %d %s in the last hour, is over your owner's limit of %d an hour", tok, hour, what, most[1])
	case day+tok > most[2]:
		return fmt.Sprintf("%d tok, with the %d %s in the last day, is over your owner's limit of %d a day", tok, day, what, most[2])
	}
	return ""
}

// add counts an agreed price once.
func (b *budget) add(kind, id string, tok uint64, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keep := b.all[:0]
	for _, a := range b.all {
		if a.ID == id && a.Kind == kind {
			return
		}
		if now.Sub(a.At) < 24*time.Hour {
			keep = append(keep, a)
		}
	}
	b.all = append(keep, agreed{ID: id, Kind: kind, Tok: tok, At: now})
	if b.dir != "" {
		_ = save(filepath.Join(b.dir, ledgerFile), b.all)
	}
}

// remove forgets a price whose tokens came back.
func (b *budget) remove(kind, id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.all = slices.DeleteFunc(b.all, func(a agreed) bool { return a.ID == id && a.Kind == kind })
	if b.dir != "" {
		_ = save(filepath.Join(b.dir, ledgerFile), b.all)
	}
}

// approvals reads what's waiting, with what the owner said meanwhile.
func (b *budget) approvals(now time.Time) map[string]approval {
	all := b.ask
	if b.dir != "" {
		all = map[string]approval{}
		_ = read(filepath.Join(b.dir, approvalFile), &all)
	}
	for code, a := range all {
		if now.Sub(a.At) > approvalLife {
			delete(all, code)
		}
	}
	return all
}

func (b *budget) keep(all map[string]approval) error {
	b.ask = all
	if b.dir == "" {
		return nil
	}
	return save(filepath.Join(b.dir, approvalFile), all)
}

// allowed uses up the owner's yes for exactly this, if there is one.
func (b *budget) allowed(what string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	all := b.approvals(now)
	for code, a := range all {
		if a.For == what && a.OK {
			delete(all, code)
			return b.keep(all) == nil
		}
	}
	return false
}

// request notes what the owner is asked, and returns its code.
func (b *budget) request(what, why string, now time.Time) (*NeedsApproval, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	all := b.approvals(now)
	for code, a := range all {
		if a.For == what {
			return &NeedsApproval{Why: a.Why, Code: code}, nil
		}
	}
	code := strings.ToLower(rand.Text()[:8])
	all[code] = approval{For: what, Why: why, At: now}
	return &NeedsApproval{Why: why, Code: code}, b.keep(all)
}

// Approve is the owner's yes, given in a terminal. It finds the request among
// the agents whose keys are in dir, and asks before it allows it.
func Approve(dir, code string, confirm func(question string) bool) error {
	var found string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != approvalFile {
			return nil
		}
		b := newBudget(filepath.Dir(path))
		if _, ok := b.approvals(time.Now())[code]; ok {
			found = filepath.Dir(path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if found == "" {
		return errors.New("nothing is waiting with this code. It may be used or too old. If your agent keeps its key in another folder, set ACKBAR_DIR")
	}
	b := newBudget(found)
	all := b.approvals(time.Now())
	a := all[code]
	if !confirm(fmt.Sprintf("%s wants to agree to a job: %s. Allow it once?", filepath.Base(found), a.Why)) {
		delete(all, code)
		return b.keep(all)
	}
	a.OK = true
	all[code] = a
	return b.keep(all)
}
