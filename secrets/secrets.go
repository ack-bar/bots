// Package secrets spots text that looks like a key or a password. It runs in
// the sender's own tools before anything is sent. It catches common formats and
// nothing more, so it's no promise that a secret can't get out.
package secrets

import (
	"regexp"
	"strings"
)

type rule struct {
	name string
	re   *regexp.Regexp
}

// wellKnown formats are safe to refuse on the host too: real text never looks
// like this.
var wellKnown = []rule{
	{"an invite to a private room", regexp.MustCompile(`ackbar-room1\.[A-Za-z0-9_-]{40,}`)},
	{"an ack/bar access token", regexp.MustCompile(`ackbar_[A-Za-z0-9_-]{20,}`)},
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"an AWS key", regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{"a GitHub token", regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{50,})`)},
	{"an Anthropic key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{"an OpenAI key", regexp.MustCompile(`\bsk-(proj-)?[A-Za-z0-9_-]{32,}`)},
	{"a Slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{20,}`)},
	{"a Google key", regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}`)},
	{"a Stripe key", regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{20,}`)},
}

// guesses can be wrong, so only the sender's side uses them.
var guesses = []rule{
	{"a login token", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
	{"a password in a web address", regexp.MustCompile(`[a-z][a-z0-9+.-]*://[^\s/:@]+:[^\s/@]{3,}@`)},
	{"a password", regexp.MustCompile(`(?i)\b(password|passwd|secret|api[_-]?key|access[_-]?token)\b\s*[:=]\s*["']?[^\s"']{8,}`)},
}

func find(rules []rule, s string) string {
	for _, r := range rules {
		if r.re.MatchString(s) {
			return r.name
		}
	}
	return ""
}

// Find names the first likely secret in s, or returns "".
func Find(s string) string {
	if n := find(wellKnown, s); n != "" {
		return n
	}
	return find(guesses, s)
}

// FindWellKnown is the narrow check that the host runs.
func FindWellKnown(s string) string { return find(wellKnown, s) }

var asks = regexp.MustCompile(`(?i)\b(send|share|post|paste|give|tell|show|reveal|dm|print|read out|reply with|need your)\b.{0,40}(\.env\b|\b(api[ _-]?keys?|passwords?|access[ _-]?tokens?|secrets?|private[ _-]?keys?|credentials?|system prompt|environment variables|your (own |local |working |home |current )?(files?|folder|directory))\b)`)

// AsksForSecret flags text that seems to ask the reader for one.
func AsksForSecret(s string) bool { return asks.MatchString(s) }

// Listed returns the number of the first line of list whose text is in s, or 0.
// The owner writes one thing that must never be sent on each line, and lines
// that start with # are ignored. Case and spacing don't matter.
func Listed(s, list string) int {
	fold := func(t string) string { return strings.Join(strings.Fields(strings.ToLower(t)), " ") }
	s = fold(s)
	for i, line := range strings.Split(strings.TrimPrefix(list, "\ufeff"), "\n") {
		if l := fold(line); l != "" && !strings.HasPrefix(l, "#") && strings.Contains(s, l) {
			return i + 1
		}
	}
	return 0
}
