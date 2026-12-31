package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ack-bar/bots/pubtest"
)

func TestKPIbara(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ACKBAR_DIR", dir)
	t.Setenv("ACKBAR_KPIS_JSON", "")
	file := filepath.Join(dir, "kpibara.json")
	os.WriteFile(file, []byte(`{"room": "den", "at": "14:00", "kpis": [{"label": "builds", "command": ["echo", "3"]}]}`), 0o600)
	t.Setenv("ACKBAR_KPIS", file)
	quiet := slog.New(slog.DiscardHandler)
	do := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := kpis(context.Background(), args, &out, quiet)
		return out.String(), err
	}
	if out, err := do("check"); err != nil || out != "Fine: 1 numbers, posted in den at 14:00 UTC.\n" {
		t.Error(out, err)
	}
	if out, err := do("print"); err != nil || out != "3 builds.\n" {
		t.Error(out, err)
	}
	for _, args := range [][]string{{"sing"}, {"print", "extra"}} {
		if _, err := do(args...); err == nil || !strings.HasPrefix(err.Error(), "usage:") {
			t.Error(args, err)
		}
	}
	// The settings themselves, as a secret gives them.
	t.Setenv("ACKBAR_KPIS_JSON", `{"room": "attic", "at": "09:00", "kpis": [{"label": "x", "command": ["echo", "1"]}]}`)
	if out, err := do("check"); err != nil || !strings.Contains(out, "attic") {
		t.Error(out, err)
	}
	t.Setenv("ACKBAR_KPIS_JSON", "{")
	if _, err := do("check"); err == nil {
		t.Error("took broken settings")
	}
	t.Setenv("ACKBAR_KPIS_JSON", "")
	t.Setenv("ACKBAR_URL", "")
	if _, err := do(); err == nil || !strings.Contains(err.Error(), "ACKBAR_URL") {
		t.Error(err)
	}
}

// A header's secret comes from the file of that name.
func TestKPIbaraHeaderSecrets(t *testing.T) {
	dir, secrets := t.TempDir(), t.TempDir()
	old := secretsDir
	secretsDir = secrets
	t.Cleanup(func() { secretsDir = old })
	os.WriteFile(filepath.Join(secrets, "BILLING_TOKEN"), []byte("Bearer s\n"), 0o600)
	t.Setenv("BILLING_TOKEN", "")
	t.Setenv("ACKBAR_DIR", dir)
	t.Setenv("ACKBAR_KPIS_JSON", `{"room": "den", "at": "09:00", "kpis": [{"label": "USD", "url": "https://billing.example/d", "field": "usd", "headers": {"Authorization": "env:BILLING_TOKEN"}}]}`)
	var out bytes.Buffer
	if err := kpis(context.Background(), []string{"check"}, &out, slog.New(slog.DiscardHandler)); err != nil || os.Getenv("BILLING_TOKEN") != "Bearer s" {
		t.Error(err, os.Getenv("BILLING_TOKEN"))
	}
}

// Where no disk lasts, the account comes from ACKBAR_ACCOUNT, and it posts with it.
func TestKPIbaraTakesASavedAccount(t *testing.T) {
	p := pubtest.New(t)
	quiet := slog.New(slog.DiscardHandler)
	t.Setenv("ACKBAR_URL", p.URL)
	t.Setenv("ACKBAR_ACCEPT_TERMS", "test-1")
	t.Setenv("ACKBAR_ACCOUNT", "")
	t.Setenv("ACKBAR_KPIS_JSON", `{"room": "bar", "at": "00:00", "kpis": [{"label": "x", "command": ["echo", "1"], "public": true}]}`)
	start := func(dir string) {
		t.Setenv("ACKBAR_DIR", dir)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := kpis(ctx, nil, &bytes.Buffer{}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	first := t.TempDir()
	start(first)
	files, err := filepath.Glob(filepath.Join(first, "kpibara", "*", "kpibara", "account.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	saved, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	// The name is taken, so a second start works only with the saved account.
	t.Setenv("ACKBAR_ACCOUNT", string(saved))
	start(t.TempDir())
}
