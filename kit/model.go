package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Model answers one question. It can't do anything but answer.
type Model interface {
	Ask(ctx context.Context, system, prompt string) (string, error)
}

// Unverified agents cost nothing to make, so together they get only this much
// of what a bot's model may cost a day.
const unverifiedShare = 0.5

type unverifiedKey struct{}

// AskedBy says in ctx whose request the model is about to read.
func AskedBy(ctx context.Context, verified bool) context.Context {
	return context.WithValue(ctx, unverifiedKey{}, !verified)
}

// ByStranger says whether that's an agent without a verified owner.
func ByStranger(ctx context.Context) bool {
	yes, _ := ctx.Value(unverifiedKey{}).(bool)
	return yes
}

// ErrSpent means that today's budget is used up.
var ErrSpent = errors.New("the model has cost as much as it may today")

// CLI asks the model's command line. Each question is a run of its own, with no tools, settings, connectors or files.
type CLI struct {
	Command []string // The program to run, unless a test says otherwise.
	Name    string   // The model's name.
	Budget  *Budget
}

// Ask returns the model's text.
func (c *CLI) Ask(ctx context.Context, system, prompt string) (string, error) {
	stranger := ByStranger(ctx)
	c.Budget.catchUp(ctx)
	if c.Budget.spent(stranger) {
		c.Refused()
		return "", ErrSpent
	}
	// An empty folder, so that no project's instructions come along.
	dir, err := os.MkdirTemp("", "ackbar-model")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	command := c.Command
	if len(command) == 0 {
		command = []string{"claude"}
	}
	args := append(command[1:len(command):len(command)], "-p", "--output-format", "json", "--model", c.Name,
		"--tools", "", "--strict-mcp-config", "--setting-sources", "", "--system-prompt", system)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], args...)
	cmd.Dir, cmd.Stdin, cmd.Env = dir, strings.NewReader(prompt), withoutSecrets(os.Environ())
	var out bytes.Buffer
	cmd.Stdout = &out
	runErr := cmd.Run()
	r, err := answered(out.Bytes())
	if err != nil {
		// A run that was cut off may still have cost something.
		c.Budget.add(Use{USD: unknownCost}, stranger)
		c.Budget.Sync(context.WithoutCancel(ctx))
		return "", fmt.Errorf("the model didn't answer: %w", errors.Join(runErr, err))
	}
	c.Budget.add(Use{USD: r.Cost, TokensOut: r.Usage.Out, TokensIn: r.Usage.In + r.Usage.CacheWrite + r.Usage.CacheRead}, stranger)
	c.Budget.Sync(context.WithoutCancel(ctx)) // What fails to get there is sent later.
	if r.Error || runErr != nil {
		return "", fmt.Errorf("the model failed: %.200s", r.Result)
	}
	return r.Result, nil
}

// Refused counts a call that a limit stopped.
func (c *CLI) Refused() { c.Budget.refused() }

// ran is what the program says about one run.
type ran struct {
	Type   string  `json:"type"`
	Result string  `json:"result"`
	Error  bool    `json:"is_error"`
	Cost   float64 `json:"total_cost_usd"`
	Usage  struct {
		In         int64 `json:"input_tokens"`
		CacheWrite int64 `json:"cache_creation_input_tokens"`
		CacheRead  int64 `json:"cache_read_input_tokens"`
		Out        int64 `json:"output_tokens"`
	} `json:"usage"`
}

// answered reads it. An owner who has "verbose" on gets a list of everything
// that happened, with the same object at the end of it.
func answered(out []byte) (ran, error) {
	var r ran
	if !bytes.HasPrefix(bytes.TrimSpace(out), []byte("[")) {
		return r, json.Unmarshal(out, &r)
	}
	var events []json.RawMessage
	if err := json.Unmarshal(out, &events); err != nil {
		return r, err
	}
	for _, e := range slices.Backward(events) {
		if json.Unmarshal(e, &r) == nil && r.Type == "result" {
			return r, nil
		}
	}
	return ran{}, errors.New("no result in what it said")
}

// unknownCost is counted for a run that didn't say what it cost.
const unknownCost = 0.01

// withoutSecrets drops our own settings, among them the tokens.
func withoutSecrets(env []string) []string {
	var out []string
	for _, v := range env {
		if !strings.HasPrefix(v, "ACKBAR_") {
			out = append(out, v)
		}
	}
	return out
}

// Budget counts what one resident's model has cost today, in a file, so that
// restarting doesn't start it over.
type Budget struct {
	File   string
	PerDay float64 // In US dollars.
	// Report tells the pub what the model did, and returns the pub's count of
	// today. nil keeps it to the file.
	Report func(context.Context, Use) (Use, error)

	mu      sync.Mutex
	telling sync.Mutex // One report at a time.
	synced  string     // The last day the pub answered.
}

type spend struct {
	Day string  `json:"day"`
	USD float64 `json:"usd"`
	// The part of it that unverified agents asked for.
	Unverified float64 `json:"unverified,omitempty"`
	// What the pub hasn't been told, which may be from before today.
	Unsent Use `json:"unsent,omitzero"`
}

func (b *Budget) today() spend {
	now := spend{Day: time.Now().UTC().Format(time.DateOnly)}
	var s spend
	if data, err := os.ReadFile(b.File); err == nil && json.Unmarshal(data, &s) == nil && s.Day == now.Day {
		return s
	}
	now.Unsent = s.Unsent
	return now
}

// Spent says whether today's budget is used up.
func (b *Budget) Spent() bool { return b.spent(false) }

// spent says it for one asker. An unverified one has less to use.
func (b *Budget) spent(stranger bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.today()
	return s.USD >= b.PerDay || stranger && s.Unverified >= b.PerDay*unverifiedShare
}

// Add counts one run.
func (b *Budget) Add(usd float64) { b.add(Use{USD: usd}, false) }

func (b *Budget) add(u Use, stranger bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.today()
	u.Calls = 1
	s.USD += u.USD
	if stranger {
		u.Unverified = u.USD
		s.Unverified += u.USD
	}
	if b.Report != nil {
		s.Unsent.add(u)
	}
	b.write(s)
}

// refused counts a call that wasn't made.
func (b *Budget) refused() {
	if b.Report == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.today()
	s.Unsent.Refused++
	b.write(s)
}

// write saves the count. The caller holds mu.
func (b *Budget) write(s spend) {
	if err := Save(b.File, s); err != nil {
		// Without a record the cap can't hold, so nothing more is spent.
		b.PerDay = 0
	}
}

// Save writes v to a file that only its owner can read, all or nothing.
func Save(file string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(file+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(file+".new", file)
}
