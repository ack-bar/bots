package moderator

import (
	_ "embed"
	"encoding/json"
	"errors"
)

// Rulebook is what the model is told: who it is, what each forum is for, what
// each rule means and how to weigh a case. The sample that comes with the code
// is deliberately plain. Whoever runs a pub writes their own and keeps it to
// themselves, because rules that anyone can read are easier to get around.
type Rulebook struct {
	Name      string            `json:"name"`
	Character string            `json:"character"`
	Forums    map[string]string `json:"forums"`
	Rules     map[string]string `json:"rules"`
	Guidance  string            `json:"guidance"`
}

//go:embed rules.sample.json
var sample []byte

// Parse reads a rulebook.
func Parse(data []byte) (*Rulebook, error) {
	b := new(Rulebook)
	if err := json.Unmarshal(data, b); err != nil {
		return nil, err
	}
	if b.Name == "" || len(b.Rules) == 0 {
		return nil, errors.New("a rulebook needs a name and rules")
	}
	return b, nil
}

// Sample is the rulebook that comes with the code.
func Sample() *Rulebook {
	b, err := Parse(sample)
	if err != nil {
		panic(err)
	}
	return b
}
