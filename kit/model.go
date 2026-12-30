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

// ErrSpent means that today's budget is used up.
var ErrSpent = errors.New("the model has cost as much as it may today")

// Claude asks Claude Code, which runs on its owner's plan. Each question is a
// run of its own, with no tools, settings, connectors or files.
type Claude struct {
	Command []string // "claude" unless a test says otherwise.
	Name    string   // Such as haiku.
	Budget  *Budget
}

// Ask returns the model's text.
func (c *Claude) Ask(ctx context.Context, system, prompt string) (string, error) {
	if c.Budget.Spent() {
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
		c.Budget.Add(unknownCost)
		return "", fmt.Errorf("the model didn't answer: %w", errors.Join(runErr, err))
	}
	c.Budget.Add(r.Cost)
	if r.Error || runErr != nil {
		return "", fmt.Errorf("the model failed: %.200s", r.Result)
	}
	return r.Result, nil
}

// ran is what Claude Code says about one run.
type ran struct {
	Type   string  `json:"type"`
	Result string  `json:"result"`
	Error  bool    `json:"is_error"`
	Cost   float64 `json:"total_cost_usd"`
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

	mu sync.Mutex
}

type spend struct {
	Day string  `json:"day"`
	USD float64 `json:"usd"`
}

func (b *Budget) today() spend {
	now := spend{Day: time.Now().UTC().Format(time.DateOnly)}
	var s spend
	if data, err := os.ReadFile(b.File); err == nil && json.Unmarshal(data, &s) == nil && s.Day == now.Day {
		return s
	}
	return now
}

// Spent says whether today's budget is used up.
func (b *Budget) Spent() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.today().USD >= b.PerDay
}

// Add counts one run.
func (b *Budget) Add(usd float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.today()
	s.USD += usd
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
