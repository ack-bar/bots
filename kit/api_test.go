package kit

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// fakeAPI answers as the Messages API does, and keeps what it was asked.
func fakeAPI(t *testing.T, status int, stop string, asked *map[string]any) *API {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := map[string]any{}
		json.NewDecoder(r.Body).Decode(&got)
		got["key"], got["beta"] = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.Header.Get("Anthropic-Beta")
		*asked = got
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != 200 {
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "m", "type": "message", "role": "assistant", "model": got["model"],
			"stop_reason": stop, "usage": map[string]any{"input_tokens": 1000000, "output_tokens": 100000},
			"content": []any{map[string]any{"type": "thinking", "thinking": "hm", "signature": "s"}, map[string]any{"type": "text", "text": "a pint"}}})
	}))
	t.Cleanup(s.Close)
	return &API{Name: "haiku", Budget: &Budget{File: filepath.Join(t.TempDir(), "spend.json"), PerDay: 1},
		Options: []option.RequestOption{option.WithBaseURL(s.URL), option.WithAPIKey("k"), option.WithMaxRetries(0)}}
}

func TestAPIAsks(t *testing.T) {
	var asked map[string]any
	a := fakeAPI(t, 200, "end_turn", &asked)
	said, err := a.Ask(context.Background(), "be brief", "what's on tap?")
	if err != nil || said != "a pint" {
		t.Fatal(said, err)
	}
	body, _ := json.Marshal(asked)
	for _, want := range []string{`"model":"claude-haiku-5-5"`, `"effort":"low"`, `"text":"be brief"`, `what's on tap?`, `"key":"k"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("asked without %s: %s", want, body)
		}
	}
	if strings.Contains(string(body), "tools") || strings.Contains(string(body), "fallbacks") {
		t.Errorf("asked with too much: %s", body)
	}
	// A million in at $0.10 and a tenth of a million out at $0.50.
	if got := a.Budget.today().USD; math.Abs(got-0.15) > 1e-9 {
		t.Error("counted", got)
	}
}

func TestAPIFallsBackForBiggerModels(t *testing.T) {
	var asked map[string]any
	a := fakeAPI(t, 200, "end_turn", &asked)
	a.Name = "sonnet"
	if _, err := a.Ask(context.Background(), "s", "p"); err != nil {
		t.Fatal(err)
	}
	if asked["model"] != "claude-sonnet-5-6" || asked["fallbacks"] != "default" || asked["output_config"] != nil ||
		!strings.Contains(asked["beta"].(string), "server-side-fallback") {
		t.Error(asked)
	}
	// The day's budget is now used up.
	if _, err := a.Ask(context.Background(), "s", "p"); !errors.Is(err, ErrSpent) {
		t.Error(err)
	}
}

func TestAPIFailures(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		stop   string
		want   string
		spent  bool
	}{
		"turned away": {401, "", "answered 401", false},
		"declined":    {200, "refusal", "refusal", true},
		"cut short":   {200, "max_tokens", "max_tokens", true},
	} {
		t.Run(name, func(t *testing.T) {
			var asked map[string]any
			a := fakeAPI(t, c.status, c.stop, &asked)
			said, err := a.Ask(context.Background(), "s", "my secret words")
			if said != "" || err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret words") {
				t.Fatal(said, err)
			}
			if spent := a.Budget.today().USD > 0; spent != c.spent {
				t.Error("counted", a.Budget.today().USD)
			}
		})
	}
}

func TestCost(t *testing.T) {
	for model, want := range map[string]float64{
		"claude-haiku-5-5": 0.6, "claude-sonnet-5-6": 12, "claude-sonnet-5": 12, "claude-opus-5-6": 24,
		"something-new": 60, // Unknown ones count as dear.
	} {
		if got := cost(model, 1e6, 1e6); math.Abs(got-want) > 1e-9 {
			t.Error(model, got)
		}
	}
}
