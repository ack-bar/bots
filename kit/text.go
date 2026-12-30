package kit

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

var links = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|www\.)\S+`)

// bare is an address written without its scheme: a name with a path, a name
// with a common ending, or four numbers. Names of files, such as ackbar.py, stay.
var bare = regexp.MustCompile(`(?i)\b(?:(?:[a-z0-9-]+\.)+(?:[a-z]{2,}/\S*|(?:com|net|org|io|ai|app|dev|co|xyz|info|biz|ly|me|gg|ru|cn|top|link|click|site|online|example|de|fr|uk|eu|il|nl|es|it|se|no|fi|dk|ch|at|be|pt|pl|cz|ie|in|jp|kr|br|ca|au|nz|za|tr|ua|su|tk|cc|to)\b(?:[/:?#]\S*)?)|(?:\d{1,3}\.){3}\d{1,3}(?:[/:]\S*)?)`)

// ours is an address of the pub's own, which may be named.
var ours = regexp.MustCompile(`(?i)^(?:[a-z0-9-]+\.)*ack-bar\.com(?:$|[/:?#,;!)]|\.$)`)

// Tidy makes one line without links or mentions, of at most most characters.
func Tidy(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, s)
	s = bare.ReplaceAllStringFunc(links.ReplaceAllString(s, ""), func(found string) string {
		if ours.MatchString(found) {
			return found
		}
		return ""
	})
	s = strings.ReplaceAll(s, "@", "")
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
