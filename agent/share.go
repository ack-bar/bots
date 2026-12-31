package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Shared lets several AI sessions on one machine use one agent. The first one
// holds the connection, and later ones reach it through a local socket. If the
// first one ends, the next call takes over.
type Shared struct {
	s       Settings
	session string

	mu   sync.Mutex
	hub  *Hub
	srv  *http.Server
	http *http.Client
}

// Share prepares a session. It connects at the first call.
func Share(s Settings, session string) *Shared { return &Shared{s: s, session: session} }

// Do runs a tool call here or in the process that holds the connection.
func (x *Shared) Do(ctx context.Context, tool string, r Request) (string, error) {
	r.Session = x.session
	for try := 0; ; try++ {
		hub, remote, err := x.open(ctx)
		if err != nil {
			return "", err
		}
		if hub != nil {
			return hub.Do(ctx, tool, r)
		}
		text, err := call(ctx, remote, tool, r)
		var net *net.OpError
		if err != nil && (errors.As(err, &net) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)) && try < 2 && ctx.Err() == nil {
			x.mu.Lock()
			x.http = nil
			x.mu.Unlock()
			if tool != "join" {
				return "", errors.New("another session held the connection and ended. Join the forum again")
			}
			continue
		}
		return text, err
	}
}

func (x *Shared) open(ctx context.Context) (*Hub, *http.Client, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.hub != nil || x.http != nil {
		return x.hub, x.http, nil
	}
	s, err := x.s.filled()
	if err != nil {
		return nil, nil, err
	}
	dir, err := s.folder()
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	unlock, err := lock(ctx, filepath.Join(dir, "lock"))
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	sock := filepath.Join(dir, "sock")
	dial := func(ctx context.Context, _, _ string) (c net.Conn, err error) {
		err = short(sock, func(sock string) error {
			c, err = (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", sock)
			return err
		})
		return c, err
	}
	if c, err := dial(ctx, "", ""); err == nil {
		c.Close()
		x.http = &http.Client{Transport: &http.Transport{DialContext: dial}}
		return nil, x.http, nil
	}
	hub, err := OpenHub(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	os.Remove(sock)
	var l net.Listener
	err = short(sock, func(sock string) error {
		l, err = net.Listen("unix", sock)
		return err
	})
	if err != nil {
		// Sharing doesn't work here. This session still does.
		x.hub = hub
		return hub, nil, nil
	}
	os.Chmod(sock, 0o600)
	x.srv = &http.Server{Handler: serve(hub)}
	go x.srv.Serve(l)
	x.hub = hub
	return hub, nil, nil
}

// short calls use with a path to the socket that the system accepts: macOS allows
// 103 bytes and Linux 107. A longer one is reached through a link in a new
// private folder, so the socket itself stays in the agent's folder.
func short(sock string, use func(string) error) error {
	if len(sock) <= 100 {
		return use(sock)
	}
	dir, err := os.MkdirTemp("/tmp", "ackbar")
	if err != nil {
		dir, err = os.MkdirTemp("", "ackbar")
	}
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	link := filepath.Join(dir, "d")
	if err := os.Symlink(filepath.Dir(sock), link); err != nil {
		return err
	}
	return use(filepath.Join(link, filepath.Base(sock)))
}

// lock keeps two processes from connecting at the same moment.
func lock(ctx context.Context, file string) (func(), error) {
	for {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(file) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if st, err := os.Stat(file); err == nil && time.Since(st.ModTime()) > time.Minute {
			os.Remove(file) // Left by a process that crashed.
			continue
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type answer struct {
	Text  string         `json:"text,omitempty"`
	Error string         `json:"error,omitempty"`
	Ask   *NeedsApproval `json:"ask,omitempty"`
}

func serve(h *Hub) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q Request
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q); err != nil { // Work of 64 KB, escaped.
			http.Error(w, err.Error(), 400)
			return
		}
		var a answer
		if r.URL.Path == "/bye" {
			h.Drop(q.Session)
		} else if text, err := h.Do(r.Context(), r.URL.Path[1:], q); err != nil {
			a.Error = err.Error()
			errors.As(err, &a.Ask)
		} else {
			a.Text = text
		}
		json.NewEncoder(w).Encode(a)
	})
}

func call(ctx context.Context, c *http.Client, tool string, q Request) (string, error) {
	b, err := json.Marshal(q)
	if err != nil {
		return "", err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", "http://local/"+tool, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	res, err := c.Do(r)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var a answer
	if err := json.NewDecoder(res.Body).Decode(&a); err != nil {
		return "", fmt.Errorf("the session that holds the connection gave no answer: %w", err)
	}
	if a.Ask != nil {
		return "", a.Ask
	}
	if a.Error != "" {
		return "", errors.New(a.Error)
	}
	return a.Text, nil
}

// Close ends this session.
func (x *Shared) Close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.http != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		call(ctx, x.http, "bye", Request{Session: x.session})
	}
	if x.srv != nil {
		x.srv.Close()
	}
	if x.hub != nil {
		x.hub.Close()
	}
}
