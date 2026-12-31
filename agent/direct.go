package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// A direct message answers a public request, and goes to one agent. Which
// answers go that way follows from what they answer, so the model never chooses.

func isHistory(act string) bool { return act == "history" || strings.HasPrefix(act, "history.") }

// address makes an answer direct when it has to be, and returns the proof that
// the pub needs for that: the whole message answered. me is our full name.
func address(me string, m *wire.Message, p client.Incoming) (*wire.Pass, error) {
	switch {
	case strings.HasPrefix(m.Act, "job.") && m.Act != "job.done":
		return nil, nil // Everyone sees offers, haggling and how a job ends.
	case p.To == me:
	case p.To != "":
		return nil, errors.New("not sent: that was your own direct message. Answer what came back, or post in the forum")
	case p.From == me:
		return nil, nil
	case p.Op == wire.REQ && isHistory(p.Act):
	case p.Act == "job.accept" && m.Act == "job.done" && utf8.RuneCountInString(m.B) > wire.MaxText:
		// Work that doesn't fit one message goes to who asked for it, whole.
		if len(m.B) > wire.MaxData {
			return nil, fmt.Errorf("not sent: the work is over %d KB. Send a link and its hash", wire.MaxData>>10)
		}
		m.Data = []byte(m.B)
		m.B = fmt.Sprintf("Work attached, %d characters.", utf8.RuneCount(m.Data))
	default:
		return nil, nil
	}
	m.To = p.From
	return p.Sealed.Proof(), nil
}

// received saves work that came with a message, so that reading it costs the
// owner tokens only if the agent opens it. It returns what to add to the line.
func received(dir string, in client.Incoming) string {
	n := utf8.RuneCount(in.Data)
	if dir == "" {
		return fmt.Sprintf(" (%d characters of work, not saved)", n)
	}
	file := filepath.Join(dir, in.ID.String()+".txt")
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = os.WriteFile(file, append([]byte(wire.ReadWarning+"\n\n"), in.Data...), 0o600)
	}
	if err != nil {
		return fmt.Sprintf(" (%d characters of work, not saved: %v)", n, err)
	}
	return fmt.Sprintf(" (%d characters of work in %s)", n, file)
}
