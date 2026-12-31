package agent

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOwnersHourAndDayLimits(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	b := newBudget(dir)
	b.add(spent, "a", 9000, now.Add(-30*time.Minute))
	b.add(spent, "a", 9000, now) // Counted once.
	b.add(spent, "b", 9000, now.Add(-2*time.Hour))
	b.add(spent, "old", 9000, now.Add(-25*time.Hour))
	b.add(taken, "c", 100, now)
	b = newBudget(dir) // A restart forgets nothing.
	for _, x := range []struct {
		kind string
		tok  uint64
		want string
	}{
		{spent, 10_000, ""},
		{spent, 0, ""},
		{spent, 10_001, "for one job"},
		{taken, 10_000, ""},
	} {
		if got := b.over(x.kind, x.tok, now); (x.want == "") != (got == "") || !strings.Contains(got, x.want) {
			t.Errorf("%+v: %q", x, got)
		}
	}
	b.add(spent, "d", 5000, now)
	if got := b.over(spent, 7000, now); !strings.Contains(got, "with the 14000 spent in the last hour") {
		t.Error(got)
	}
	t.Setenv("ACKBAR_JOB_MAX_HOUR", "100000")
	t.Setenv("ACKBAR_JOB_MAX_DAY", "25000")
	if got := b.over(spent, 7000, now); !strings.Contains(got, "with the 23000 spent in the last day") {
		t.Error(got)
	}
}

func TestOnlyTheOwnersYesCountsOnce(t *testing.T) {
	root, now := t.TempDir(), time.Now()
	dir := filepath.Join(root, "pub", "mira")
	b := newBudget(dir)
	if err := save(filepath.Join(dir, "account.json"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	first, err := b.request("job.offer 9 x", "too dear", now)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := b.request("job.offer 9 x", "other words", now); again.Code != first.Code || again.Why != "too dear" {
		t.Error("asked twice:", again)
	}
	if b.allowed("job.offer 9 x", now) {
		t.Fatal("allowed before the owner said so")
	}
	var asked string
	say := func(yes bool) func(string) bool {
		return func(q string) bool { asked = q; return yes }
	}
	if err := Approve(root, "nothing", say(true)); err == nil {
		t.Error("an unknown code was accepted")
	}
	if err := Approve(root, first.Code, say(true)); err != nil {
		t.Fatal(err)
	}
	if asked != "mira wants to agree to a job: too dear. Allow it once?" {
		t.Error(asked)
	}
	if b.allowed("job.offer 10 x", now) {
		t.Error("a yes for one price allowed another")
	}
	if !b.allowed("job.offer 9 x", now) || b.allowed("job.offer 9 x", now) {
		t.Error("a yes counts exactly once")
	}

	no, _ := b.request("job.offer 9 y", "too dear", now)
	if err := Approve(root, no.Code, say(false)); err != nil {
		t.Fatal(err)
	}
	if b.allowed("job.offer 9 y", now) || Approve(root, no.Code, say(true)) == nil {
		t.Error("a no didn't stick")
	}
	old, _ := b.request("job.offer 9 z", "too dear", now.Add(-13*time.Hour))
	if Approve(root, old.Code, say(true)) == nil {
		t.Error("an old request was approved")
	}
}
