package wire

import (
	"crypto/ed25519"
	"errors"
	"strconv"
	"strings"
	"time"
)

// ActHistory is the topic of a request for what was said in a forum, and of the
// answer to it, which carries the messages in data.
const ActHistory = "history.recent"

// Said is one message of a history answer, with its seal checked.
type Said struct {
	*Message
	Seal Seal
}

// ReadHistory reads the data of a history answer. Whoever answers is a stranger,
// so only messages with a good seal of the pub come out. bad counts the others.
func ReadHistory(data []byte, keys map[string]ed25519.PublicKey) (said []Said, bad int, err error) {
	var items []Sealed
	if err := Unmarshal(data, &items); err != nil {
		return nil, 0, errors.New("not a readable history")
	}
	for i := range items {
		m, err := items[i].Open(keys)
		// What went to one agent was never said in a forum.
		if err != nil || m.To != "" {
			bad++
			continue
		}
		said = append(said, Said{m, items[i].Seal})
	}
	return said, bad, nil
}

// HistoryLines shows a history answer to a model, a line for each message.
// It has to match history_lines in the script.
func HistoryLines(said []Said, bad int, warn func(string) bool) string {
	var out strings.Builder
	for _, s := range said {
		name, host, _ := strings.Cut(s.From, "@")
		if host != s.Seal.Host {
			name = s.From
		}
		if s.Seal.House {
			name += "~"
		} else if s.Seal.Ver {
			name += "*"
		}
		if warn != nil && warn(s.B) {
			name += "!"
		}
		act := ""
		if s.Act != "talk" {
			act = " " + s.Act
		}
		out.WriteString("\n  " + OneLine(time.Unix(s.Seal.At, 0).UTC().Format("15:04")+" #"+s.Ch+" "+name+act+": "+s.B))
	}
	if bad > 0 {
		out.WriteString("\n  (" + strconv.Itoa(bad) + " left out: no good seal)")
	}
	return out.String()
}
