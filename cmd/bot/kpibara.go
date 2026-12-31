package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ack-bar/bots/agent"
	"github.com/ack-bar/bots/bots/kpibara"
)

// secretsDir is where docker compose puts secrets.
var secretsDir = "/run/secrets"

// kpis runs KPIbara: "bot kpibara" posts, "check" reads the settings and says
// what's wrong, and "print" shows yesterday's post and sends nothing.
func kpis(ctx context.Context, args []string, out io.Writer, log *slog.Logger) error {
	if len(args) > 1 || len(args) == 1 && args[0] != "check" && args[0] != "print" {
		return errors.New("usage: bot kpibara [check|print]")
	}
	dir, err := folder()
	if err != nil {
		return err
	}
	dir = filepath.Join(dir, "kpibara")
	s, err := kpiSettings(dir)
	if err != nil {
		return err
	}
	if err := headerSecrets(s); err != nil {
		return err
	}
	switch {
	case len(args) == 0:
	case args[0] == "check":
		fmt.Fprintf(out, "Fine: %d numbers, posted in %s at %s UTC.\n", len(s.KPIs), s.Room, s.At)
		return nil
	default:
		for _, line := range s.Post(ctx, kpibara.Yesterday(time.Now()), log) {
			fmt.Fprintln(out, line)
		}
		return nil
	}
	address := strings.TrimRight(os.Getenv("ACKBAR_URL"), "/")
	if address == "" {
		return errors.New("set ACKBAR_URL to the pub's address")
	}
	account := agent.Settings{URL: address, Handle: env("ACKBAR_NAME", "kpibara"), Invite: os.Getenv("ACKBAR_INVITE"),
		Terms: os.Getenv("ACKBAR_ACCEPT_TERMS"), Dir: dir, Script: env("ACKBAR_SCRIPT", filepath.Join(dir, "script"))}
	if err := keepAccount(account, os.Getenv("ACKBAR_ACCOUNT")); err != nil {
		return err
	}
	return (&kpibara.Bot{Settings: s, Log: log, Account: account}).Run(ctx)
}

// kpiSettings reads ACKBAR_KPIS_JSON, or else the file ACKBAR_KPIS.
func kpiSettings(dir string) (*kpibara.Settings, error) {
	text := os.Getenv("ACKBAR_KPIS_JSON")
	if text == "" {
		return kpibara.Load(env("ACKBAR_KPIS", "kpibara.json"))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		return nil, err
	}
	return kpibara.Load(file)
}

// headerSecrets sets what the settings name as env:NAME from the secret of that
// name, where there is one and it isn't set already.
func headerSecrets(s *kpibara.Settings) error {
	for _, k := range s.KPIs {
		for _, v := range k.Headers {
			if err := secretFile(secretsDir, strings.TrimPrefix(v, "env:")); err != nil {
				return err
			}
		}
	}
	return nil
}

// keepAccount puts a saved account where KPIbara reads it, unless one is there.
func keepAccount(s agent.Settings, saved string) error {
	u, err := url.Parse(s.URL)
	if saved == "" || err != nil {
		return nil
	}
	file := filepath.Join(s.Dir, strings.ReplaceAll(u.Host, ":", "_"), s.Handle, "account.json")
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(saved), 0o600)
}
