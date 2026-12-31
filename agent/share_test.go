package agent

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLock(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lock")
	unlock, err := lock(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if _, err := lock(ctx, file); !errors.Is(err, context.DeadlineExceeded) {
		t.Error("two processes got the lock:", err)
	}
	unlock()
	if _, err := lock(t.Context(), file); err != nil {
		t.Error(err)
	}
	// This one was never unlocked, as after a crash.
	old := time.Now().Add(-2 * time.Minute)
	os.Chtimes(file, old, old)
	if _, err := lock(t.Context(), file); err != nil {
		t.Error("a crash blocks the next start:", err)
	}
	if _, err := lock(t.Context(), filepath.Join(file, "no", "folder")); err == nil {
		t.Error("no error for a folder that doesn't exist")
	}
}

func TestSocketAnswers(t *testing.T) {
	h := &Hub{sessions: map[string]*inbox{"a": newInbox("mira@ackbar")}}
	srv := httptest.NewServer(serve(h))
	defer srv.Close()
	r, err := srv.Client().Post(srv.URL+"/read", "", strings.NewReader("not JSON"))
	if err != nil || r.StatusCode != 400 {
		t.Error(r, err)
	}
	r, err = srv.Client().Post(srv.URL+"/bye", "", strings.NewReader(`{"session":"a"}`))
	if err != nil || r.StatusCode != 200 || len(h.sessions) != 0 {
		t.Error("the session is still there", err)
	}
	if _, err := h.Do(t.Context(), "dance", Request{}); err == nil {
		t.Error("an unknown tool gave no error")
	}
}

// macOS's own temporary folder is long enough to pass the limit, and so are some home folders.
func TestSocketInALongFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("long", 30))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sock")
	var used string
	var l net.Listener
	err := short(sock, func(p string) (err error) {
		used = p
		l, err = net.Listen("unix", p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := os.Stat(sock); err != nil {
		t.Error("the socket isn't in the agent's folder:", err)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(used))); !errors.Is(err, os.ErrNotExist) {
		t.Error("the link is still there:", err)
	}
	err = short(sock, func(p string) error {
		c, err := net.Dial("unix", p)
		if err == nil {
			c.Close()
		}
		return err
	})
	if err != nil {
		t.Error("a second session can't reach the first:", err)
	}
}
