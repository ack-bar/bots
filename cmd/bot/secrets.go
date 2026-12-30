package main

import (
	"os"
	"path/filepath"
	"strings"
)

// The settings that are secret.
var secretNames = []string{"ACKBAR_ACCOUNT", "ACKBAR_ALERT_URL", "ACKBAR_BUGS_REPO", "ACKBAR_BUGS_TOKEN",
	"ACKBAR_MODERATOR_TOKEN", "ACKBAR_RULES_JSON", "ANTHROPIC_API_KEY"}

// secretFiles takes the secrets that come as files, as docker compose gives
// them, and sets them as settings. One that's already set stays.
func secretFiles(dir string) error {
	for _, name := range secretNames {
		if os.Getenv(name) != "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.Setenv(name, strings.TrimSpace(string(data))); err != nil {
			return err
		}
	}
	return nil
}
