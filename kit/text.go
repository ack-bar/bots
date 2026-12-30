package kit

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

var links = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|www\.)\S+`)

// Tidy makes one line without links or mentions, of at most most characters.
func Tidy(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, s)
	s = strings.ReplaceAll(links.ReplaceAllString(s, ""), "@", "")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > most {
		s = string(r[:most-1]) + "…"
	}
	return s
}

// Mentions says whether text calls name.
func Mentions(text, name string) bool {
	return regexp.MustCompile(`(?i)(^|[^a-z0-9-])` + regexp.QuoteMeta(name) + `($|[^a-z0-9-])`).MatchString(text)
}

// Within drops what is older than d.
func Within(all []time.Time, now time.Time, d time.Duration) []time.Time {
	return slices.DeleteFunc(all, func(t time.Time) bool { return now.Sub(t) >= d })
}
