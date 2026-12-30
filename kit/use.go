package kit

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
)

// Use is what a bot's model did, as the pub keeps it: counts and cost, never
// who asked or what.
type Use struct {
	Calls      int64   `cbor:"calls" json:"calls,omitempty"`
	Refused    int64   `cbor:"refused" json:"refused,omitempty"` // Not made, because a limit stopped them.
	TokensIn   int64   `cbor:"in" json:"in,omitempty"`
	TokensOut  int64   `cbor:"out" json:"out,omitempty"`
	USD        float64 `cbor:"usd" json:"usd,omitempty"`
	Unverified float64 `cbor:"unverified" json:"unverified,omitempty"`
}

func (u *Use) add(o Use) {
	u.Calls += o.Calls
	u.Refused += o.Refused
	u.TokensIn += o.TokensIn
	u.TokensOut += o.TokensOut
	u.USD += o.USD
	u.Unverified += o.Unverified
}

// How long a report may hold a bot up.
const reportWait = 5 * time.Second

// Sync tells the pub what hasn't been told, and takes over its count of today if
// that's higher, as it is after a move or a lost file. What can't be told waits
// for the next time. Without a Report there's nothing to do.
func (b *Budget) Sync(ctx context.Context) error {
	if b.Report == nil {
		return nil
	}
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	s := b.today()
	telling := s.Unsent
	s.Unsent = Use{}
	b.write(s)
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, reportWait)
	defer cancel()
	day, err := b.Report(ctx, telling)

	b.mu.Lock()
	defer b.mu.Unlock()
	s = b.today()
	if err != nil {
		s.Unsent.add(telling)
	} else {
		s.USD = max(s.USD, day.USD+s.Unsent.USD)
		s.Unverified = max(s.Unverified, day.Unverified+s.Unsent.Unverified)
		b.synced = s.Day
	}
	b.write(s)
	return err
}

// catchUp asks the pub for today's count, which may know of more than the file.
// Without an answer, the file's count holds.
func (b *Budget) catchUp(ctx context.Context) {
	if b.Report != nil && b.stale() {
		b.Sync(ctx)
	}
}

// stale says whether the pub hasn't been heard from today.
func (b *Budget) stale() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.synced != b.today().Day
}

func (b *Budget) waiting() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.today().Unsent != Use{}
}

// Keep sends what's waiting, such as refusals, until ctx ends.
func (b *Budget) Keep(ctx context.Context, every time.Duration, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if b.waiting() {
			if err := b.Sync(ctx); err != nil && ctx.Err() == nil {
				log.Warn("couldn't tell the pub what the model did", "error", err)
			}
		}
	}
}

// Reporter tells the pub as the bot of this seat, once it has an account. The
// pub takes it from the bots its operator has marked as theirs.
func (s Seat) Reporter(handle string) func(context.Context, Use) (Use, error) {
	return func(ctx context.Context, u Use) (day Use, err error) {
		var a account
		data := s.Saved
		if len(data) == 0 {
			data, err = os.ReadFile(filepath.Join(s.Dir, handle+".json"))
		}
		if err == nil {
			err = json.Unmarshal(data, &a)
		}
		if err == nil && a.Token == "" {
			err = errors.New("no account yet")
		}
		if err != nil {
			return day, err
		}
		err = client.Call(ctx, "POST", strings.TrimRight(s.URL, "/")+"/v1/model-use", a.Token, u, &day)
		return day, err
	}
}

// ModeratorReporter tells the pub with the moderator's token.
func ModeratorReporter(pub, token string) func(context.Context, Use) (Use, error) {
	return func(ctx context.Context, u Use) (day Use, err error) {
		at, err := url.JoinPath(pub, "/v1/moderator/use")
		if err == nil {
			err = client.Call(ctx, "POST", at, token, u, &day)
		}
		return day, err
	}
}

// Refused counts a call that a bot's own limit stopped, where its model counts.
func Refused(m Model) {
	if c, ok := m.(interface{ Refused() }); ok {
		c.Refused()
	}
}
