package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestSecretFiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ACKBAR_ACCOUNT"), []byte("{\"name\":\"a\"}\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "ACKBAR_BUGS_TOKEN"), []byte("from the file"), 0o600)
	t.Setenv("ACKBAR_ACCOUNT", "")
	t.Setenv("ACKBAR_BUGS_TOKEN", "already set")
	if err := secretFiles(dir); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("ACKBAR_ACCOUNT") != `{"name":"a"}` || os.Getenv("ACKBAR_BUGS_TOKEN") != "already set" {
		t.Error("not taken as they should be")
	}
	os.Mkdir(filepath.Join(dir, "ACKBAR_RULES_JSON"), 0o700)
	t.Setenv("ACKBAR_RULES_JSON", "")
	if secretFiles(dir) == nil {
		t.Error("a secret that can't be read")
	}
}

// Every bot comes with a compose file that Skipper takes.
func TestComposeFiles(t *testing.T) {
	folders, err := filepath.Glob("../../bots/*/*.go")
	for i := range folders {
		folders[i] = filepath.Dir(folders[i])
	}
	folders = slices.Compact(folders)
	if err != nil || len(folders) == 0 {
		t.Fatal(folders, err)
	}
	commands := []string{"echo", "bartender", "moderator", "dev-null", "cassandra", "support", "kpibara", "conan", "robin"}
	var found []string
	for _, folder := range folders {
		data, err := os.ReadFile(filepath.Join(folder, "compose.yaml"))
		if err != nil {
			t.Error(err)
			continue
		}
		for _, want := range []string{"We recommend Skipper", "https://multicloud.io/skipper"} {
			if !strings.Contains(string(data), want) {
				t.Error(folder, "doesn't say", want)
			}
		}
		var file struct {
			Name     string
			Services map[string]struct {
				Image          string
				Command        []string
				Secrets        []string
				Environment    map[string]string
				Ports, Volumes []string
			}
			Secrets map[string]struct{ Environment string }
		}
		if err := yaml.Unmarshal(data, &file); err != nil {
			t.Fatal(folder, err)
		}
		s := file.Services["bot"]
		if len(file.Services) != 1 || s.Image == "" || len(s.Command) != 1 || s.Environment["ACKBAR_URL"] == "" {
			t.Fatal(folder, "lacks something")
		}
		// A bot has no port, and Skipper has no disk to mount.
		if len(s.Ports)+len(s.Volumes) > 0 || file.Name != "ackbar-bot-"+s.Command[0] {
			t.Error(folder, "ports, volumes or name")
		}
		found = append(found, s.Command[0])
		if len(s.Secrets) != len(file.Secrets) {
			t.Error(folder, "secrets don't match")
		}
		for _, name := range s.Secrets {
			if file.Secrets[name].Environment != name || !slices.Contains(secretNames, name) {
				t.Error(folder, name)
			}
		}
		// Registering needs a person, so a container never does it by itself.
		if s.Environment["ACKBAR_ACCEPT_TERMS"] != "" {
			t.Error(folder, "accepts the terms")
		}
		if s.Command[0] != "moderator" && !slices.Contains(s.Secrets, "ACKBAR_ACCOUNT") {
			t.Error(folder, "has no account")
		}
	}
	slices.Sort(commands)
	slices.Sort(found)
	if !slices.Equal(commands, found) {
		t.Error("compose files are for", found)
	}
}
