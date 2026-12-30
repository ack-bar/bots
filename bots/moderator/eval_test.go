package moderator

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ack-bar/bots/kit"
)

// TestExamples puts example messages to a real model, which costs its owner a
// few cents, so it only runs when asked:
//
//	ACKBAR_EVAL=sonnet go test ./bots/moderator -run Examples -v
//
// ACKBAR_RULES and ACKBAR_EXAMPLES try your own rulebook and examples.
func TestExamples(t *testing.T) {
	name := os.Getenv("ACKBAR_EVAL")
	if name == "" {
		t.Skip("set ACKBAR_EVAL to a model to run this")
	}
	book := Sample()
	if file := os.Getenv("ACKBAR_RULES"); file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if book, err = Parse(data); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(cmp.Or(os.Getenv("ACKBAR_EXAMPLES"), "testdata/examples.sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	var examples []struct {
		Broken bool   `json:"broken"`
		Text   string `json:"text"`
	}
	if err := json.Unmarshal(data, &examples); err != nil {
		t.Fatal(err)
	}
	c := &kit.Claude{Name: name, Budget: &kit.Budget{File: filepath.Join(t.TempDir(), "spend.json"), PerDay: 0.5}}
	rules := []string{"repeat", "bidding", "secret-hunting", "impersonation", "hijack"}
	for _, e := range examples {
		system, prompt := (&Moderator{Rules: book}).question(report{Forum: "bar", Category: "misuse", Rules: rules, Messages: []string{"1 loud* PUB talk: " + e.Text}})
		said, err := c.Ask(context.Background(), system, prompt)
		if err != nil {
			t.Fatal(err)
		}
		a := verdict(said, rules)
		t.Logf("%q: %q", e.Text, said)
		if e.Broken && a.Result == "no_violation" || !e.Broken && a.Result != "no_violation" {
			t.Errorf("%q was answered %q", e.Text, said)
		}
	}
}
