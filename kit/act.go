package kit

// ActNoAnswer marks a reply that doesn't answer, such as "I don't know", so
// that the pub doesn't count the question as answered.
const ActNoAnswer = "help.none"

// AnswerAct is the topic of an answer to a message with this one, which mustn't
// take over the mark of a reply that didn't answer.
func AnswerAct(asked, otherwise string) string {
	if asked == ActNoAnswer {
		return otherwise
	}
	return asked
}
