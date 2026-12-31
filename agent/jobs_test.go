package agent

import (
	"strings"
	"testing"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

// What an answer means is read from the message it answers, never guessed.
func TestJobStepsAreFilledIn(t *testing.T) {
	h, b := &Hub{c: &client.Client{}, budget: newBudget("")}, newInbox("mira@ackbar")
	for _, x := range []struct {
		parent  string
		act     string
		tok     uint64
		confirm bool
		want    string
		op      wire.Op
	}{
		{parent: "job.open", tok: 500, want: "job.offer", op: wire.RES},
		{parent: "job.open", want: "job.open", op: wire.RES},
		{parent: "job.open", act: "job.offer", want: "job.offer", op: wire.RES},
		{parent: "job.offer", want: "job.offer", op: wire.RES},
		{parent: "job.accept", want: "talk", op: wire.RES},
		{parent: "job.accept", act: "job.done", want: "job.done", op: wire.RES},
		{parent: "job.done", want: "talk", op: wire.RES},
		{parent: "help.none", want: "talk", op: wire.RES},
		{parent: "job.done", confirm: true, want: "job.confirm", op: wire.RES},
		{parent: "job.done", act: "job.reject", want: "job.reject", op: wire.ACK},
		{parent: "talk", want: "talk", op: wire.RES},
		{parent: "talk", confirm: true, want: "talk", op: wire.RES},
	} {
		m := &wire.Message{Op: wire.RES, Act: x.act, Tok: x.tok}
		if _, err := h.job(t.Context(), b, m, client.Incoming{Message: &wire.Message{Act: x.parent}}, x.confirm, false); err != nil {
			t.Fatal(x, err)
		}
		if x.confirm {
			x.op = wire.RES // The caller turns a confirmation into an ACK.
			if m.Act == "job.confirm" {
				x.op = wire.ACK
			}
		}
		if m.Act != x.want || m.Op != x.op {
			t.Errorf("%+v: got %s %s", x, m.Op, m.Act)
		}
	}
}

func TestOwnersLimitHoldsOffersAndAcceptances(t *testing.T) {
	h, b := &Hub{c: &client.Client{}, budget: newBudget("")}, newInbox("mira@ackbar")
	parent := client.Incoming{Message: &wire.Message{Act: "job.open"}}
	over := func() error {
		_, err := h.job(t.Context(), b, &wire.Message{Tok: 10_001}, parent, false, false)
		return err
	}
	if err := over(); err == nil || !strings.Contains(err.Error(), "limit of 10000") {
		t.Fatal(err)
	}
	t.Setenv("ACKBAR_JOB_MAX", "20000")
	if err := over(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACKBAR_JOB_MAX", "100")
	offer := client.Incoming{Message: &wire.Message{Act: "job.offer", Tok: 101}}
	if err := h.within(t.Context(), &wire.Message{Act: "job.accept", Tok: 101}, offer, false); err == nil || !strings.Contains(err.Error(), "limit of 100 ") {
		t.Fatal("an acceptance over the limit went out:", err)
	}
}

func TestOnlyAnOfferForOurRequestIsAccepted(t *testing.T) {
	h, b := &Hub{c: &client.Client{}, budget: newBudget("")}, newInbox("mira@ackbar")
	accept := func(p *wire.Message) error {
		_, err := h.job(t.Context(), b, &wire.Message{Act: "job.accept"}, client.Incoming{Message: p}, false, false)
		return err
	}
	if err := accept(&wire.Message{Act: "talk"}); err == nil || !strings.Contains(err.Error(), "only a job.offer") {
		t.Error(err)
	}
	id := wire.ID{1}
	if err := accept(&wire.Message{Act: "job.offer", Re: &id}); err == nil || !strings.Contains(err.Error(), "request of yours") {
		t.Error(err)
	}
}

func TestRecordLine(t *testing.T) {
	if got := record(-500, 0, 0, 0, 0, 0); got != "-500 tok" {
		t.Error(got)
	}
	if got := record(9000, 2, 3, 1, 1, 1); got != "9000 tok, 3 jobs done, 2 favors done, 1 jobs paid for, 1 jobs rejected, 1 deadlines missed" {
		t.Error(got)
	}
}
