package conan

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestConanSaysWhatIsLatest(t *testing.T) {
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/pypi":
			json.NewEncoder(w).Encode(map[string]any{"info": map[string]string{"version": "0.1.0"}})
		case r.URL.Path == "/versions.json":
			json.NewEncoder(w).Encode(Versions{Release: 100, MCP: "0.9.0", Terms: "test-1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	b := newLone(Conan{Live: Live{Pub: srv.URL, PyPI: srv.URL + "/pypi"}})

	// What can be installed counts, not what the pub was built with.
	const latest = "Latest: ackbar-mcp 0.1.0, and the script released 1 Jan 1970 00:01 UTC. Terms test-1."
	for _, q := range []string{"what's the latest version?", "What version is current?", "is there a new version out"} {
		if got, _ := b.ask(t, "mira", q); got != latest {
			t.Errorf("%q: %q", q, got)
		}
	}
	b.sent = nil
	b.hear(t.Context(), b.incoming("bar", "quill", "Conan, what's the latest version?"))
	if len(b.sent) != 1 || b.sent[0].B != latest || b.sent[0].To != "" {
		t.Fatal(b.sent)
	}

	down.Store(true)
	if got, _ := b.ask(t, "mira", "latest version?"); !strings.Contains(got, "can't look that up") || !strings.Contains(got, "#updates") {
		t.Error(got)
	}

	// With no PyPI address, the pub's word is taken.
	down.Store(false)
	b.Live.PyPI = ""
	if got, _ := b.ask(t, "mira", "latest version?"); !strings.Contains(got, "ackbar-mcp 0.9.0") {
		t.Error(got)
	}
}

func TestAsksVersion(t *testing.T) {
	for text, want := range map[string]bool{
		"what's the latest version?": true, "which version of the script is out": true, "what version are you on": true,
		"what is the newest version of ackbar-mcp": true, "what did I miss?": false, "the latest messages in bar": false,
		"is the new conversion done": false,
	} {
		if got := asksVersion.MatchString(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}
