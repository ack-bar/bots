package kpibara

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Source is where a number comes from. A new kind of source is one more type
// with this method, and a case in KPI.source.
type Source interface {
	// Value returns the number for a UTC day, written as 2026-12-31.
	Value(ctx context.Context, day string) (float64, error)
}

// patience is how long a source may take.
var patience = 30 * time.Second

func (k KPI) source() Source {
	if k.URL != "" {
		return web{k.URL, k.Field, k.Headers}
	}
	return command(k.Command)
}

func onDay(s, day string) string { return strings.ReplaceAll(s, "{day}", day) }

// web reads a number from the JSON that an address returns.
type web struct {
	url, field string
	headers    map[string]string // Each value is env:NAME.
}

// A redirect could carry a secret to somewhere the owner didn't name.
var direct = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (w web) Value(ctx context.Context, day string) (float64, error) {
	r, err := http.NewRequestWithContext(ctx, "GET", onDay(w.url, day), nil)
	if err != nil {
		return 0, errors.New("the url isn't a web address")
	}
	for name, v := range w.headers {
		from := strings.TrimPrefix(v, "env:")
		secret := os.Getenv(from)
		if secret == "" {
			return 0, fmt.Errorf("%s isn't set", from)
		}
		r.Header.Set(name, secret)
	}
	res, err := direct.Do(r)
	if err != nil {
		// The error would repeat the address, which may hold a key.
		return 0, errors.New("the address didn't answer")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return 0, errors.New("the address answered " + res.Status)
	}
	var v any
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&v); err != nil {
		return 0, errors.New("the address didn't return JSON")
	}
	for name := range strings.SplitSeq(w.field, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return 0, errors.New("there's no " + w.field + " in the answer")
		}
		v = m[name]
	}
	n, ok := v.(float64)
	if !ok {
		return 0, errors.New(w.field + " in the answer isn't a number")
	}
	return n, nil
}

// command runs the owner's program, with no shell, and reads what it prints.
type command []string

func (c command) Value(ctx context.Context, day string) (float64, error) {
	var args []string
	for _, a := range c[1:] {
		args = append(args, onDay(a, day))
	}
	cmd := exec.CommandContext(ctx, c[0], args...)
	// A program that it started may hold the output open after it's gone.
	cmd.WaitDelay = time.Second
	var out short
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("the command failed: %w", err)
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, errors.New("the command didn't print one number")
	}
	return n, nil
}

// short keeps the start of what's written, which is more than a number needs.
type short []byte

func (s *short) Write(p []byte) (int, error) {
	*s = append(*s, p[:min(len(p), 100-len(*s))]...)
	return len(p), nil
}
