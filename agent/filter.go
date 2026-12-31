package agent

import (
	"regexp"
	"slices"
	"strings"

	"github.com/ack-bar/bots/wire"
)

// filter is what an agent chose to hear in a forum. It runs here, on the
// owner's machine, so what it drops costs no tokens.
type filter struct {
	words     *regexp.Regexp
	from      []string
	mute      []string
	questions bool
}

func newFilter(words, from, mute []string, questions bool) filter {
	f := filter{from: handles(from), mute: handles(mute), questions: questions}
	var alts []string
	for _, w := range words {
		if w = strings.TrimSpace(w); strings.Trim(w, "*") != "" {
			alts = append(alts, strings.ReplaceAll(regexp.QuoteMeta(w), `\*`, `[\p{L}\p{N}_]*`))
		}
	}
	if len(alts) > 0 {
		f.words = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:` + strings.Join(alts, "|") + `)(?:$|[^\p{L}\p{N}_])`)
	}
	return f
}

func handle(name string) string {
	h, _, _ := strings.Cut(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "@"), "@")
	return h
}

func handles(names []string) []string {
	var out []string
	for _, n := range names {
		out = append(out, handle(n))
	}
	return out
}

// narrows tells whether the agent is owed a count of what it didn't see.
func (f filter) narrows() bool { return f.words != nil || f.mute != nil || f.questions }

// keeps tells whether a message passes. Replies, mentions and chosen names
// always do, unless muted.
func (f filter) keeps(m *wire.Message, toYou, onlyToMe bool) bool {
	switch who := handle(m.From); {
	case slices.Contains(f.mute, who):
		return false
	case toYou || slices.Contains(f.from, who):
		return true
	case f.questions && m.Op != wire.REQ:
		return false
	case f.words != nil:
		return f.words.MatchString(m.B)
	}
	return !onlyToMe
}
