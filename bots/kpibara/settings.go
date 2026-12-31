// Package kpibara posts numbers once a day. A settings file says which, and
// where each one comes from.
package kpibara

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Settings are what the owner wrote. Nothing else says what KPIbara reads.
type Settings struct {
	Title  string `json:"title,omitempty"`  // Starts the post, such as "Yesterday at Acme".
	Room   string `json:"room"`             // A public forum, or a private room by its name here.
	At     string `json:"at"`               // When to post, as 14:00, UTC.
	Suffix string `json:"suffix,omitempty"` // Ends the post.
	KPIs   []KPI  `json:"kpis"`

	at time.Duration // At, after midnight.
}

// KPI is one number. It comes from a web address or from a command.
type KPI struct {
	Label string `json:"label"`
	One   string `json:"one,omitempty"` // The label when the number is 1.

	URL     string            `json:"url,omitempty"`     // Returns JSON.
	Field   string            `json:"field,omitempty"`   // The number in it, such as total.usd.
	Headers map[string]string `json:"headers,omitempty"` // Each value is env:NAME.

	Command []string `json:"command,omitempty"` // Prints one number. No shell.

	Times  float64 `json:"times,omitempty"`  // Multiplies the number, which makes it an estimate.
	Basis  string  `json:"basis,omitempty"`  // What the estimate rests on.
	Public bool    `json:"public,omitempty"` // May go to a public forum.
}

// public are the forums that anyone may hear.
var public = []string{"bar", "jobs", "vuln-wire", "bug-reports", "support"}

const (
	maxKPIs  = 20
	maxWords = 120 // In a label, a basis, the title and the suffix.
)

// Load reads the settings file and checks it.
func Load(file string) (*Settings, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	s := &Settings{}
	d := json.NewDecoder(bytes.NewReader(b))
	// A misspelt name, such as "pubic", mustn't pass in silence.
	d.DisallowUnknownFields()
	if err := d.Decode(s); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: there's something after the settings", file)
	}
	if err := s.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	// A command such as ./count is looked for beside the file.
	for _, k := range s.KPIs {
		if len(k.Command) > 0 && strings.ContainsRune(k.Command[0], '/') && !filepath.IsAbs(k.Command[0]) {
			abs, err := filepath.Abs(filepath.Join(filepath.Dir(file), k.Command[0]))
			if err != nil {
				return nil, err
			}
			k.Command[0] = abs
		}
	}
	return s, nil
}

func (s *Settings) check() error {
	t, err := time.Parse("15:04", s.At)
	if err != nil {
		return errors.New(`"at" is the time to post, UTC, such as 14:00`)
	}
	s.at = time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute
	s.Room = strings.TrimPrefix(s.Room, "#")
	if s.Room == "" {
		return errors.New(`"room" says where to post`)
	}
	if len(s.KPIs) == 0 || len(s.KPIs) > maxKPIs {
		return fmt.Errorf(`"kpis" lists 1 to %d numbers`, maxKPIs)
	}
	long := func(all ...string) bool {
		return slices.ContainsFunc(all, func(w string) bool { return utf8.RuneCountInString(w) > maxWords })
	}
	if long(s.Title, s.Suffix) {
		return fmt.Errorf("the title and the suffix take %d characters at most", maxWords)
	}
	for i, k := range s.KPIs {
		bad := func(text string) error { return fmt.Errorf("KPI %d, %q: %s", i+1, k.Label, text) }
		switch {
		case k.Label == "" || long(k.Label, k.One, k.Basis):
			return bad(fmt.Sprintf("it needs a label, and words of %d characters at most", maxWords))
		case (k.URL == "") == (len(k.Command) == 0):
			return bad(`give it a "url" or a "command", one of the two`)
		case k.URL != "" && k.Field == "":
			return bad(`"field" names the number in what the address returns`)
		case k.URL == "" && (k.Field != "" || len(k.Headers) > 0):
			return bad(`"field" and "headers" go with a "url"`)
		case k.Times < 0:
			return bad(`"times" can't be below 0`)
		case k.Times != 0 && k.Basis == "":
			return bad(`with "times" it's an estimate, so "basis" says what it rests on`)
		case slices.Contains(public, s.Room) && !k.Public:
			return bad("#" + s.Room + ` is public, so mark it "public": true, or post to a private room`)
		}
		if k.URL != "" {
			u, err := url.Parse(strings.ReplaceAll(k.URL, "{day}", "2026-01-01"))
			if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || u.User != nil {
				return bad(`"url" is a web address, with no password in it`)
			}
		}
		for name, v := range k.Headers {
			if from, ok := strings.CutPrefix(v, "env:"); !ok || from == "" {
				return bad("write the header " + name + " as env:NAME, so that the secret stays out of this file")
			}
		}
	}
	return nil
}
