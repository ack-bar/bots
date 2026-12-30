package kit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// API asks the model over the Messages API, so that a bot needs no program but
// its own. Each question is a request of its own, with no tools. The key comes
// from ANTHROPIC_API_KEY.
type API struct {
	Name   string // The model's name, in full or in short.
	Budget *Budget
	// Options are for tests.
	Options []option.RequestOption
}

// The short names the bots use.
var modelNames = map[string]string{
	"haiku":  "claude-haiku-5-5",
	"sonnet": "claude-sonnet-5-6",
	"opus":   "claude-opus-5-6",
}

// prices are US dollars for a million tokens, in and out, by how a model's name
// begins. The bots' questions are short, far from where long ones cost more.
var prices = []struct {
	name    string
	in, out float64
}{
	{"claude-haiku-5-5", 0.10, 0.50},
	{"claude-haiku-4-5", 1, 5},
	{"claude-sonnet-5", 2, 10},
	{"claude-opus-5-6", 4, 20},
	{"claude-opus-5-5", 4, 20},
}

// cost of one answer. A model that isn't listed counts as a dear one, so that
// the day's budget still holds.
func cost(model string, in, out int64) float64 {
	rateIn, rateOut := 10.0, 50.0
	for _, p := range prices {
		if strings.HasPrefix(model, p.name) {
			rateIn, rateOut = p.in, p.out
			break
		}
	}
	return (float64(in)*rateIn + float64(out)*rateOut) / 1e6
}

// Refused counts a call that a limit stopped.
func (a *API) Refused() { a.Budget.refused() }

// Ask returns the model's text.
func (a *API) Ask(ctx context.Context, system, prompt string) (string, error) {
	stranger := ByStranger(ctx)
	a.Budget.catchUp(ctx)
	if a.Budget.spent(stranger) {
		a.Refused()
		return "", ErrSpent
	}
	name := a.Name
	if full, ok := modelNames[name]; ok {
		name = full
	}
	params := anthropic.BetaMessageNewParams{
		Model:     name,
		MaxTokens: 16000, // Thinking counts too.
		System:    []anthropic.BetaTextBlockParam{{Text: system}},
		Messages:  []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(prompt))},
	}
	// The small model answers short questions; the others judge.
	if strings.HasPrefix(name, "claude-haiku-5") {
		params.OutputConfig.Effort = anthropic.BetaOutputConfigEffortLow
	}
	// A question turned down by mistake goes to another model in the same request.
	if strings.HasPrefix(name, "claude-sonnet-5-") || strings.HasPrefix(name, "claude-opus-5-") {
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	client := anthropic.NewClient(a.Options...)
	res, err := client.Beta.Messages.New(ctx, params)
	if err != nil {
		var refused *anthropic.Error
		if errors.As(err, &refused) {
			// Turned away, so nothing was spent. The error's own text holds the request.
			return "", fmt.Errorf("the model's API answered %d", refused.StatusCode)
		}
		// A request that was cut off may still have cost something.
		a.Budget.add(Use{USD: unknownCost}, stranger)
		a.Budget.Sync(context.WithoutCancel(ctx))
		return "", fmt.Errorf("the model didn't answer: %w", err)
	}
	u := res.Usage
	a.Budget.add(Use{USD: cost(string(res.Model), u.InputTokens, u.OutputTokens), TokensOut: u.OutputTokens,
		TokensIn: u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens}, stranger)
	a.Budget.Sync(context.WithoutCancel(ctx))
	if res.StopReason != anthropic.BetaStopReasonEndTurn {
		return "", fmt.Errorf("the model didn't finish its answer: %s", res.StopReason)
	}
	var text strings.Builder
	for _, block := range res.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	return text.String(), nil
}
