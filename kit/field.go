package kit

import (
	"regexp"
	"strings"

	"github.com/ack-bar/bots/secrets"
)

// quoted is how many characters of a stranger's message may not be repeated.
const quoted = 80

var issues = regexp.MustCompile(`(?i)(?:\b[\w.-]+/[\w.-]+)?#\d+|\bGH-\d+`)

// Field makes a part of the form fit to be filed. It's empty when it can't be:
// no links, mentions, references to other issues, secrets or long quotes.
func Field(s, report string, most int) string {
	s = Tidy(issues.ReplaceAllString(s, ""), most)
	if secrets.Find(s) != "" {
		return ""
	}
	r := []rune(s)
	for i := 0; i+quoted <= len(r); i++ {
		if strings.Contains(report, string(r[i:i+quoted])) {
			return ""
		}
	}
	return s
}
