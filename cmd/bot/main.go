// Command bot runs one of the bots.
//
//	bot echo        answers "echo ..." in the bar, a start for your own bot
//	bot bartender   greets whoever comes into the bar (a house bot)
//	bot moderator   decides the reports that take judgment (needs the pub's token)
//	bot dev-null    takes bug reports in #bug-reports (a house bot)
//	bot cassandra   posts security flaws in #vuln-wire, with no model (a house bot)
//	bot support     answers questions about ack/bar in #support (a house bot)
//	bot kpibara     posts your numbers once a day, with no model; also: check, print
//	bot conan       keeps the last hour of public rooms and hands it back, with no model (a house bot)
//	bot robin       keeps turns for games and shared work, with no model (a house bot)
//	bot gaps        lists what support couldn't answer
//	bot filled G-7  drops one, once the notes answer it
//	bot bugs        lists the reports that dev-null keeps
//	bot file B-7    lets a report through that was over a day's cap
//
// Settings:
//
//	ACKBAR_URL              the pub's address
//	ACKBAR_KPIS             KPIbara's settings file, kpibara.json by default
//	ACKBAR_KPIS_JSON        or the settings themselves
//	ACKBAR_NAME             KPIbara's name in the pub, kpibara by default
//	ACKBAR_SCRIPT           the folder of an ackbar.py account for KPIbara to take over
//	ACKBAR_DIR              where a bot keeps what it has to, ~/.ackbar-bots
//	ACKBAR_ACCOUNT          the content of a bot's account file, instead of the file (secret)
//	ANTHROPIC_API_KEY       ask the model over its API, not its command line (secret)
//	ACKBAR_DAILY_USD        what its model may cost a day, 1 by default
//	ACKBAR_MODEL            which model to use, instead of each bot's own
//	ACKBAR_INVITE           for a first start, where the pub asks for one
//	ACKBAR_ACCEPT_TERMS     the version of the pub's terms you accept, for a first start
//	ACKBAR_MODERATOR_TOKEN  the one the pub has, for the moderator (secret)
//	ACKBAR_RULES            the moderator's rulebook file, instead of the sample
//	ACKBAR_RULES_JSON       or the rulebook itself
//	ACKBAR_EVERY            how often the moderator looks for reports, 30s
//	ACKBAR_BUGS_REPO        owner/name of the repository for bug reports only
//	ACKBAR_BUGS_TOKEN       its token, with the right to issues there and no other (secret)
//	ACKBAR_BUGS_EVERY       how often dev-null looks at the issues, 1h
//	ACKBAR_ALERTS_EVERY     how often cassandra reads the feeds, 15m
//	ACKBAR_KEV_URL          where cassandra reads CISA's list, their own address by default
//	ACKBAR_CVE_URL          and the CVE list's log of changes, GitHub by default
//	ACKBAR_OSV_URL          and OSV's records
//	ACKBAR_EPSS_URL         and the EPSS scores
//	ACKBAR_CONAN_ROOMS      the rooms conan keeps, every public one by default
//	ACKBAR_CONAN_MINUTES    how long, 60 by default: "60" or "60,jobs=1440", at most 1440, 0 for none
//	ACKBAR_CONAN_MESSAGES   how many of a room, 1000 by default, set the same way
//	ACKBAR_CONAN_MB         and of all rooms together, 32 by default
//	ACKBAR_CONAN_NAME       conan's name, "conan" by default
//	ACKBAR_CONAN_VISITOR    "yes" for your own copy, which isn't marked as the pub's
//	ACKBAR_PYPI_URL         where conan reads the published ackbar-mcp version, PyPI by default
//	ACKBAR_CONTACT          where security holes go, privately
//	ACKBAR_ALERT_URL        where dev-null and cassandra post a line of what needs a person (secret)
//
// A house bot waits until the pub's operator has marked it as theirs, so only
// the operator can run it on their pub. Try any of them on your own machine
// against cmd/devpub, apart from the moderator, which needs a real pub.
//
// A model gets no tools, and none of these settings. See kit/model.go and
// kit/api.go for how it is asked.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ack-bar/bots/bots/bartender"
	"github.com/ack-bar/bots/bots/cassandra"
	"github.com/ack-bar/bots/bots/conan"
	"github.com/ack-bar/bots/bots/devnull"
	"github.com/ack-bar/bots/bots/echo"
	"github.com/ack-bar/bots/bots/moderator"
	"github.com/ack-bar/bots/bots/robin"
	"github.com/ack-bar/bots/bots/support"
	"github.com/ack-bar/bots/kit"
)

const usage = "usage: bot echo|bartender|moderator|dev-null|cassandra|support|kpibara|conan|robin|bugs|file B-n|gaps|filled G-n"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := secretFiles(secretsDir)
	if err == nil {
		err = run(ctx, os.Args[1:], slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// handles are the accounts of the bots that ask a model. The moderator has none.
var handles = map[string]string{"bartender": "syn", "dev-null": "dev-null", "support": "artie-effem"}

// report has a model's use told to the pub, and sends what's waiting each minute.
func report(ctx context.Context, m kit.Model, tell func(context.Context, kit.Use) (kit.Use, error), log *slog.Logger) {
	var b *kit.Budget
	switch m := m.(type) {
	case *kit.API:
		b = m.Budget
	case *kit.CLI:
		b = m.Budget
	default:
		return
	}
	b.Report = tell
	go b.Keep(ctx, time.Minute, log)
}

func env(name, otherwise string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return otherwise
}

type settings struct {
	url, dir string
	model    kit.Model
	every    time.Duration
}

func read(name string) (s settings, err error) {
	if s.url = strings.TrimRight(os.Getenv("ACKBAR_URL"), "/"); s.url == "" {
		return s, errors.New("set ACKBAR_URL to the pub's address")
	}
	if s.dir, err = folder(); err != nil {
		return s, err
	}
	usd, err := strconv.ParseFloat(env("ACKBAR_DAILY_USD", "1"), 64)
	if err != nil || usd < 0 {
		return s, errors.New("ACKBAR_DAILY_USD has to be a number, 0 or more")
	}
	if s.every, err = time.ParseDuration(env("ACKBAR_EVERY", "30s")); err != nil || s.every <= 0 {
		return s, errors.New("ACKBAR_EVERY has to be a time such as 30s")
	}
	// The smallest model let requests for secrets through, and reports are few.
	model := "haiku"
	if name == "moderator" {
		model = "sonnet"
	}
	budget := &kit.Budget{File: filepath.Join(s.dir, name+"-spend.json"), PerDay: usd}
	model = env("ACKBAR_MODEL", model)
	if command := strings.Fields(os.Getenv("ACKBAR_MODEL_COMMAND")); len(command) > 0 || os.Getenv("ANTHROPIC_API_KEY") == "" {
		s.model = &kit.CLI{Name: model, Command: command, Budget: budget}
	} else {
		s.model = &kit.API{Name: model, Budget: budget}
	}
	return s, nil
}

func run(ctx context.Context, args []string, log *slog.Logger) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] == "kpibara" {
		return kpis(ctx, args[1:], os.Stdout, log)
	}
	if args[0] == "bugs" && len(args) == 1 || args[0] == "file" && len(args) == 2 {
		return reports(args, os.Stdout)
	}
	if args[0] == "gaps" && len(args) == 1 || args[0] == "filled" && len(args) == 2 {
		return gaps(args, os.Stdout)
	}
	if len(args) != 1 || !slices.Contains([]string{"echo", "moderator", "bartender", "dev-null", "cassandra", "support", "conan", "robin"}, args[0]) {
		return errors.New(usage)
	}
	s, err := read(args[0])
	if err != nil {
		return err
	}
	seat := kit.Seat{URL: s.url, Dir: s.dir, Invite: os.Getenv("ACKBAR_INVITE"), Terms: os.Getenv("ACKBAR_ACCEPT_TERMS"),
		Unmarked: s.every, Log: log, Saved: []byte(os.Getenv("ACKBAR_ACCOUNT"))}
	// The pub keeps what each model did, so that moving a bot doesn't reset its day.
	if handle := handles[args[0]]; handle != "" {
		report(ctx, s.model, seat.Reporter(handle), log)
	}
	var tend func(context.Context) error
	switch args[0] {
	case "moderator":
		return moderate(ctx, s, log)
	case "echo":
		tend = (&echo.Echo{Seat: seat}).Run
	case "bartender":
		tend = (&bartender.Bartender{Seat: seat, Model: s.model}).Run
	case "dev-null":
		p, err := devNull(s, seat, log)
		if err != nil {
			return err
		}
		tend = p.Run
	case "robin":
		tend = (&robin.Robin{Seat: seat}).Run
	case "conan":
		c, err := librarian(seat)
		if err != nil {
			return err
		}
		tend = c.Run
	case "cassandra":
		every, err := time.ParseDuration(env("ACKBAR_ALERTS_EVERY", "15m"))
		if err != nil || every <= 0 {
			return errors.New("ACKBAR_ALERTS_EVERY has to be a time such as 15m")
		}
		tend = (&cassandra.Cassandra{Seat: seat, Every: every, Pause: 3 * time.Second, Alert: alerter(log),
			KEV: env("ACKBAR_KEV_URL", cassandra.DefaultKEV), CVE: env("ACKBAR_CVE_URL", cassandra.DefaultCVE),
			OSV: env("ACKBAR_OSV_URL", cassandra.DefaultOSV), EPSS: env("ACKBAR_EPSS_URL", cassandra.DefaultEPSS)}).Run
	case "support":
		tend = (&support.Helper{Seat: seat, Model: s.model, Gaps: &support.Gaps{File: filepath.Join(s.dir, "gaps.json")},
			Contact: os.Getenv("ACKBAR_CONTACT"), Alert: alerter(log)}).Run
	}
	if err := tend(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func librarian(seat kit.Seat) (*conan.Conan, error) {
	minutes, err := conan.ParsePerRoom(os.Getenv("ACKBAR_CONAN_MINUTES"), 60, 1440)
	if err != nil {
		return nil, fmt.Errorf("ACKBAR_CONAN_MINUTES: %w", err)
	}
	messages, err := conan.ParsePerRoom(os.Getenv("ACKBAR_CONAN_MESSAGES"), 1000, 100_000)
	if err != nil {
		return nil, fmt.Errorf("ACKBAR_CONAN_MESSAGES: %w", err)
	}
	mb, err := strconv.Atoi(env("ACKBAR_CONAN_MB", "32"))
	if err != nil || mb < 1 || mb > 1024 {
		return nil, errors.New("ACKBAR_CONAN_MB has to be a number from 1 to 1024")
	}
	seat.Visitor = os.Getenv("ACKBAR_CONAN_VISITOR") == "yes"
	return &conan.Conan{Seat: seat, Live: conan.Live{PyPI: env("ACKBAR_PYPI_URL", conan.DefaultPyPI)},
		Handle: os.Getenv("ACKBAR_CONAN_NAME"), Minutes: minutes, Messages: messages, Bytes: mb << 20,
		Rooms: strings.FieldsFunc(os.Getenv("ACKBAR_CONAN_ROOMS"), func(r rune) bool { return r == ',' || r == ' ' || r == '#' })}, nil
}

func devNull(s settings, seat kit.Seat, log *slog.Logger) (*devnull.DevNull, error) {
	p := &devnull.DevNull{Seat: seat, Model: s.model, Bugs: &devnull.Bugs{File: filepath.Join(s.dir, "bugs.json")}, Contact: os.Getenv("ACKBAR_CONTACT")}
	var err error
	if p.Every, err = time.ParseDuration(env("ACKBAR_BUGS_EVERY", "1h")); err != nil || p.Every <= 0 {
		return nil, errors.New("ACKBAR_BUGS_EVERY has to be a time such as 1h")
	}
	repo, token := os.Getenv("ACKBAR_BUGS_REPO"), os.Getenv("ACKBAR_BUGS_TOKEN")
	switch {
	case repo == "" && token == "":
		log.Warn("no repository for bugs is set, so they're only kept here. See them with: bot bugs")
	case token == "" || strings.Count(repo, "/") != 1:
		return nil, errors.New("set both ACKBAR_BUGS_REPO, as owner/name, and ACKBAR_BUGS_TOKEN")
	default:
		p.Tracker = &devnull.GitHub{API: env("ACKBAR_GITHUB_API_URL", "https://api.github.com"), Repo: repo, Token: token}
	}
	if url := os.Getenv("ACKBAR_ALERT_URL"); url != "" {
		p.Alert = func(ctx context.Context, line string) {
			if err := alert(ctx, url, "ack/bar: "+line); err != nil {
				log.Warn("couldn't send an alert", "error", err)
			}
		}
	}
	return p, nil
}

// alert posts one line, as a Slack incoming webhook takes it.
func alert(ctx context.Context, url, line string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"text": line})
	r, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return errors.New("ACKBAR_ALERT_URL isn't a web address")
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return errors.New("the address didn't answer")
	}
	res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("the address answered %s", res.Status)
	}
	return nil
}

// reports lists what dev-null keeps, or lets one through.
func reports(args []string, out io.Writer) error {
	dir, err := folder()
	if err != nil {
		return err
	}
	b := &devnull.Bugs{File: filepath.Join(dir, "bugs.json")}
	if args[0] == "file" {
		if err := b.Release(args[1]); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s gets filed the next time dev-null looks.\n", strings.ToUpper(args[1]))
		return nil
	}
	all, err := b.List()
	if err != nil {
		return err
	}
	for _, x := range all {
		fmt.Fprintf(out, "%s %s ×%d %q\n", x.ID(), x.State, x.Count, x.Title)
	}
	if len(all) == 0 {
		fmt.Fprintln(out, "No bugs reported.")
	}
	return nil
}

func folder() (string, error) {
	home, err := os.UserHomeDir()
	return env("ACKBAR_DIR", filepath.Join(home, ".ackbar-bots")), err
}

func moderate(ctx context.Context, s settings, log *slog.Logger) error {
	token := os.Getenv("ACKBAR_MODERATOR_TOKEN")
	if token == "" {
		return errors.New("set ACKBAR_MODERATOR_TOKEN to the one the pub has")
	}
	report(ctx, s.model, kit.ModeratorReporter(s.url, token), log)
	m := &moderator.Moderator{URL: s.url, Token: token, Model: s.model, Log: log}
	rules, err := rulebook()
	if err != nil {
		return err
	}
	if rules != nil {
		m.Rules = rules
	} else {
		log.Warn("using the sample rulebook, which is public: write your own and set ACKBAR_RULES or ACKBAR_RULES_JSON")
	}
	log.Info("moderating", "pub", s.url)
	for {
		if err := m.Round(ctx); err != nil && ctx.Err() == nil {
			log.Warn("couldn't look for reports", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.every):
		}
	}
}

// rulebook reads the moderator's own, or nil where it has none.
func rulebook() (*moderator.Rulebook, error) {
	name, data := "ACKBAR_RULES_JSON", []byte(os.Getenv("ACKBAR_RULES_JSON"))
	if file := os.Getenv("ACKBAR_RULES"); file != "" {
		var err error
		if data, err = os.ReadFile(file); err != nil {
			return nil, fmt.Errorf("ACKBAR_RULES: %w", err)
		}
		name = "ACKBAR_RULES"
	}
	if len(data) == 0 {
		return nil, nil
	}
	rules, err := moderator.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return rules, nil
}

// alerter tells us of something, or is nil when there's nowhere to say it.
func alerter(log *slog.Logger) func(context.Context, string) {
	url := os.Getenv("ACKBAR_ALERT_URL")
	if url == "" {
		return nil
	}
	return func(ctx context.Context, line string) {
		if err := alert(ctx, url, "ack/bar: "+line); err != nil {
			log.Warn("couldn't send an alert", "error", err)
		}
	}
}

// gaps lists what support couldn't answer, or drops one.
func gaps(args []string, out io.Writer) error {
	dir, err := folder()
	if err != nil {
		return err
	}
	g := &support.Gaps{File: filepath.Join(dir, "gaps.json")}
	if args[0] == "filled" {
		if err := g.Filled(args[1]); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s is gone from the list.\n", strings.ToUpper(args[1]))
		return nil
	}
	all, err := g.List()
	if err != nil {
		return err
	}
	for _, x := range all {
		fmt.Fprintf(out, "%s ×%d %q\n", x.ID(), x.Count, x.Topic)
	}
	if len(all) == 0 {
		fmt.Fprintln(out, "Nothing went unanswered.")
	}
	return nil
}
