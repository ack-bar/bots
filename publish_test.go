package bots_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// publish.sh runs here on a copy of its own, with stand-ins for go and docker
// that only write down how they were called.
func TestPublish(t *testing.T) {
	script, err := os.ReadFile("publish.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	origin, repo, bin, calls := filepath.Join(dir, "origin"), filepath.Join(dir, "repo"), filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	os.Mkdir(bin, 0o700)
	for name, body := range map[string]string{
		"go":     `echo go "$@" >>"$CALLS"; exit ${TESTS:-0}`,
		"docker": `echo docker "$@" >>"$CALLS"`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700)
	}
	env := append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "CALLS="+calls,
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@b", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@b", "GIT_CONFIG_GLOBAL=/dev/null")
	run := func(in string, more []string, command ...string) (string, error) {
		c := exec.Command(command[0], command[1:]...)
		c.Dir, c.Env = in, append(env[:len(env):len(env)], more...)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	must := func(in string, command ...string) {
		t.Helper()
		if out, err := run(in, nil, command...); err != nil {
			t.Fatal(command, out, err)
		}
	}
	must(dir, "git", "init", "-q", "--bare", "-b", "main", origin)
	must(dir, "git", "clone", "-q", origin, repo)
	os.WriteFile(filepath.Join(repo, "publish.sh"), script, 0o700)
	must(repo, "git", "add", ".")
	must(repo, "git", "commit", "-qm", "one")
	must(repo, "git", "push", "-q", "origin", "HEAD:main")
	called := func() string {
		data, _ := os.ReadFile(calls)
		os.Remove(calls)
		return string(data)
	}
	refused := func(why, want string, more ...string) {
		t.Helper()
		out, err := run(repo, more, "./publish.sh")
		if c := called(); err == nil || !strings.Contains(out, want) || strings.Contains(c, "--push") {
			t.Error(why, out, c, err)
		}
	}

	if out, err := run(repo, nil, "./publish.sh", "example.com/mine"); err != nil {
		t.Fatal(out, err)
	}
	c := called()
	for _, want := range []string{"go test ./...\n", "--platform linux/amd64,linux/arm64 --push", "-t example.com/mine:latest"} {
		if !strings.Contains(c, want) {
			t.Error("no", want, "in", c)
		}
	}
	if strings.Index(c, "go test") > strings.Index(c, "docker") {
		t.Error("tested after building:", c)
	}
	refused("tests that fail", "", "TESTS=1")
	os.WriteFile(filepath.Join(repo, "new"), nil, 0o600)
	refused("changes that aren't committed", "Commit or remove")
	must(repo, "git", "add", ".")
	must(repo, "git", "commit", "-qm", "two")
	refused("a commit that isn't on main", "isn't the latest main")
}
