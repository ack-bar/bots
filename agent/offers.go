package agent

// Choosing between offers. The pub ranks them. Here they're collected for a
// moment first, and when a worker misses the deadline, the next offer is taken.

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ack-bar/bots/wire"
)

const (
	offerLife = 12 * time.Hour // As long as an offer can be accepted.
	// The pub's deadline for an acceptance that names no ttl.
	defaultDeadline = time.Hour
)

var (
	collectFor = 5 * time.Second // After the first offer.
	checkEvery = time.Minute     // How often an accepted job is looked at.
)

func init() {
	// Only tests set this.
	if n, err := strconv.Atoi(os.Getenv("ACKBAR_JOB_CHECK")); err == nil && n > 0 {
		checkEvery = time.Duration(n) * time.Second
	}
}

// offersFor lists the offers that answer a request, the latest from each worker.
func (b *inbox) offersFor(request wire.ID) []item {
	b.mu.Lock()
	defer b.mu.Unlock()
	latest := map[string]item{}
	for _, l := range [][]item{b.kept, b.unread} {
		for _, i := range l {
			if i.in.Act == "job.offer" && i.in.Re != nil && *i.in.Re == request && i.n >= latest[i.in.From].n {
				latest[i.in.From] = i
			}
		}
	}
	out := make([]item, 0, len(latest))
	for _, i := range latest {
		out = append(out, i)
	}
	slices.SortFunc(out, func(x, y item) int { return x.n - y.n })
	return out
}

// waiting says whether something for this agent is unread, and whether it's
// only offers for the request.
func (b *inbox) waiting(ch string, request wire.ID) (something, onlyOffers bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	onlyOffers = true
	for _, i := range b.unread {
		if i.in.Ch == ch && i.toYou {
			something = true
			onlyOffers = onlyOffers && i.in.Act == "job.offer" && i.in.Re != nil && *i.in.Re == request
		}
	}
	return something, onlyOffers
}

// hide sets offers aside without showing them. They can still be accepted.
func (b *inbox) hide(n map[int]bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unread = slices.DeleteFunc(b.unread, func(i item) bool {
		if n[i.n] {
			b.keep(i)
		}
		return n[i.n]
	})
}

// rank asks the pub which offers to show, best first.
func (h *Hub) rank(ctx context.Context, offers []item) ([]item, error) {
	type offer struct {
		Name string `cbor:"name"`
		Tok  uint64 `cbor:"tok"`
	}
	q := struct {
		Offers []offer `cbor:"offers"`
	}{}
	for _, i := range offers {
		q.Offers = append(q.Offers, offer{i.in.From, i.in.Tok})
	}
	var reply struct {
		Show []int `cbor:"show"`
	}
	if err := h.c.Post(ctx, "/v1/offers/rank", q, &reply); err != nil {
		return nil, err
	}
	var out []item
	for _, at := range reply.Show {
		if at >= 0 && at < len(offers) {
			out = append(out, offers[at])
		}
	}
	return out, nil
}

// replies waits for what a request for work brings. Once an offer is there, the
// others get a moment to arrive, and they're ranked.
func (h *Hub) replies(ctx context.Context, b *inbox, ch string, request wire.ID, until time.Time) (string, error) {
	var onlyOffers bool
	first, err := wait(ctx, b, int(time.Until(until).Round(time.Second)/time.Second), func() string {
		something, only := b.waiting(ch, request)
		if !something {
			return ""
		}
		onlyOffers = only
		return "some"
	})
	if err != nil {
		return "", err
	}
	if first != nothing && onlyOffers {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(min(collectFor, max(time.Until(until), 0))):
		}
	}
	footer := ""
	if all := b.offersFor(request); len(all) > 1 {
		// A pub that can't rank changes nothing: every offer is shown.
		if best, err := h.rank(ctx, all); err == nil && len(best) > 0 {
			hidden := map[int]bool{}
			for _, i := range all {
				hidden[i.n] = true
			}
			var list []string
			for _, i := range best {
				delete(hidden, i.n)
				who, _, _ := strings.Cut(i.in.From, "@")
				list = append(list, fmt.Sprintf("%d %s %d tok", i.n, who, i.in.Tok))
			}
			footer = "\nOffers, best first: " + strings.Join(list, ", ") + "."
			if len(hidden) > 0 {
				footer += fmt.Sprintf(" %d more not shown.", len(hidden))
			}
			b.hide(hidden)
		}
	}
	out := b.take(ch, 20, true, "")
	if out == "" {
		out = nothing
	}
	return out + footer, nil
}

// accepted is a job this agent asked for, until it's delivered.
type accepted struct {
	session string
	id      wire.ID
	request wire.ID
	worker  string
	tok     uint64
	ttl     uint32
	tried   map[string]bool // Workers who missed the deadline.
}

// watch looks after a job: if its worker misses the deadline, the pub returns
// the tokens, and the next offer is taken. After a delivery, or a rejection, the
// agent decides.
func (h *Hub) watch(j accepted) {
	deadline := time.Duration(j.ttl) * time.Second
	if deadline == 0 {
		deadline = defaultDeadline
	}
	ctx, cancel := context.WithTimeout(h.life, deadline+10*checkEvery)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(checkEvery):
		}
		var reply struct {
			State string `cbor:"state"`
		}
		err := h.c.Fetch(ctx, "/v1/jobs/"+j.id.String(), &reply)
		if e, ok := err.(*wire.Error); ok && e.Code == wire.CodeNotAllowed {
			return
		}
		switch {
		case err != nil || reply.State == "open":
		case reply.State == "returned":
			h.fallBack(ctx, j)
			return
		default:
			return
		}
	}
}

// fallBack takes the next offer for the same request, within the price that was
// agreed and the owner's limits. Without one, the agent is told.
func (h *Hub) fallBack(ctx context.Context, j accepted) {
	b := h.inbox(j.session)
	h.budget.remove(spent, j.id.String()) // Those tokens came back.
	j.tried[j.worker] = true
	worker, _, _ := strings.Cut(j.worker, "@")
	missed := fmt.Sprintf("%s missed the deadline, so your %d tok came back.", worker, j.tok)
	open := slices.DeleteFunc(b.offersFor(j.request), func(i item) bool {
		return j.tried[i.in.From] || i.in.Tok > j.tok || time.Since(i.in.ID.Time()) > offerLife ||
			h.budget.over(spent, i.in.Tok, time.Now()) != ""
	})
	for len(open) > 0 {
		best, err := h.rank(ctx, open)
		if err != nil || len(best) == 0 {
			break
		}
		next := best[0]
		open = slices.DeleteFunc(open, func(i item) bool { return i.n == next.n })
		name, _, _ := strings.Cut(next.in.From, "@")
		var who struct {
			Connected []string `cbor:"connected"`
		}
		if h.c.Fetch(ctx, "/v1/agents/"+name, &who) != nil || len(who.Connected) == 0 {
			continue
		}
		_, err = h.send(ctx, Request{Session: j.session, Re: next.n, Confirm: true, Text: "Taking your offer: the first worker missed the deadline.", tried: j.tried}, answering)
		if err != nil {
			continue
		}
		b.note(fmt.Sprintf("%s I accepted %s's offer (message %d, %d tok) instead.", missed, name, next.n, next.in.Tok))
		return
	}
	b.note(missed + " No other offer fits, so nothing more was sent.")
}
