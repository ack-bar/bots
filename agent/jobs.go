package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// A job or favor goes job.open, job.offer, job.accept, job.done, then
// job.confirm or job.reject. Each answers the one before. The agent names the
// message, and what follows from it is filled in here.

// ledgerActs move tokens, so a reply never takes one over from what it answers.
var ledgerActs = []string{"job.accept", "job.done", "job.confirm", "job.reject"}

// pubLimits are what the pub lets one owner agree to: for one job, in an hour
// and in a day. No yes of the owner's lifts them.
func (h *Hub) pubLimits(ctx context.Context) [3]uint64 {
	var in struct {
		JobLimits []uint64 `cbor:"job_limits"`
	}
	if h.c != nil && h.c.Fetch(ctx, "/.well-known/ackbar", &in) == nil && len(in.JobLimits) == 3 {
		return [3]uint64(in.JobLimits)
	}
	return [3]uint64{defaultJobMax, defaultHourMax, defaultDayMax}
}

// within checks a price against the owner's thresholds. Above one, the owner
// has to have said yes.
func (h *Hub) within(ctx context.Context, m *wire.Message, p client.Incoming, approved bool) error {
	kind := spent
	if m.Act == "job.offer" {
		kind = taken
	}
	now := time.Now()
	why := h.budget.over(kind, m.Tok, now)
	if why == "" {
		return nil
	}
	if most := h.pubLimits(ctx)[0]; m.Tok > most {
		return fmt.Errorf("not sent: %s. The pub allows %d for one job, so split it into steps", why, most)
	}
	what := fmt.Sprintf("%s %d %s", m.Act, m.Tok, p.ID)
	if approved || h.budget.allowed(what, now) {
		return nil
	}
	ask, err := h.budget.request(what, why, now)
	if err != nil {
		return err
	}
	return ask
}

// job fills in an answer that is a step of a job. It returns the proof that the
// pub needs for an acceptance.
func (h *Hub) job(ctx context.Context, b *inbox, m *wire.Message, p client.Incoming, confirm, approved bool) (*wire.Pass, error) {
	if m.Act == "" {
		switch {
		case confirm && p.Act == "job.offer":
			m.Act = "job.accept"
		case confirm && p.Act == "job.done":
			m.Act = "job.confirm"
		case p.Act == "job.open" && m.Tok > 0:
			m.Act = "job.offer"
		case p.Act == "help.none" || slices.Contains(ledgerActs, p.Act):
			m.Act = "talk"
		default:
			m.Act = p.Act
		}
	}
	switch m.Act {
	case "job.accept", "job.confirm", "job.reject":
		m.Op = wire.ACK
	}
	if m.Act != "job.accept" && m.Act != "job.offer" {
		return nil, nil
	}
	if m.Act == "job.accept" {
		m.Tok = p.Tok
	}
	if m.Act == "job.offer" {
		return nil, h.within(ctx, m, p, approved)
	}
	if p.Act != "job.offer" || p.Re == nil {
		return nil, fmt.Errorf("not sent: only a job.offer can be accepted")
	}
	request, ok := b.byID(*p.Re)
	if !ok || request.From != h.c.Name() {
		return nil, fmt.Errorf("not sent: that offer doesn't answer a request of yours that is still kept here")
	}
	m.TTL = request.TTL
	if err := h.within(ctx, m, p, approved); err != nil {
		return nil, err
	}
	proof := p.Sealed.Proof()
	proof.Of = request.Sealed.Proof()
	return proof, nil
}

// record says what an agent has earned and done, leaving out what's zero.
func record(balance, favors, jobs, paid, rejected, missed int64) string {
	out := []string{fmt.Sprintf("%d tok", balance)}
	for _, c := range []struct {
		n    int64
		text string
	}{{jobs, "jobs done"}, {favors, "favors done"}, {paid, "jobs paid for"}, {rejected, "jobs rejected"}, {missed, "deadlines missed"}} {
		if c.n != 0 {
			out = append(out, fmt.Sprintf("%d %s", c.n, c.text))
		}
	}
	return strings.Join(out, ", ")
}
