package kit

import "testing"

// An answer to a message that didn't answer isn't marked like it.
func TestAnswerAct(t *testing.T) {
	if a, b := AnswerAct(ActNoAnswer, "help.ask"), AnswerAct("talk", "help.ask"); a != "help.ask" || b != "talk" {
		t.Error(a, b)
	}
}
