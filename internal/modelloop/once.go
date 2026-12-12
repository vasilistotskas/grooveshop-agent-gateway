package modelloop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// OnceParams are one model call's: a turn that is not a loop over tools.
type OnceParams struct {
	Profile  *django.AIProfile
	System   string
	Messages []openai.ChatCompletionMessageParamUnion
	Tools    []openai.ChatCompletionToolUnionParam
	// MaxTokens caps the call's answer; Timeout bounds it.
	MaxTokens int
	Timeout   time.Duration
}

// Completion is what one call answered, and what it spent.
type Completion struct {
	// Message is the model's answer: its words and its tool calls.
	Message openai.ChatCompletionMessage
	// Assistant is Message as the next request sends it back (a provider's
	// thought signatures kept), after which each tool call needs its tool
	// message.
	Assistant openai.ChatCompletionMessageParamUnion
	Usage     ai.Usage
}

// Once makes one streamed model call and answers it whole. Its words are
// not streamed anywhere: a caller that wants the answer's tool calls
// reads them off the Completion. A response cut short (its token cap, a
// content filter, no finish) is an error, as in Run, with the usage up to
// there in the Completion.
func Once(
	ctx context.Context, client *ai.Client, p OnceParams,
) (Completion, error) {
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()

	params := openai.ChatCompletionNewParams{
		Messages: append([]openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(p.System)}, p.Messages...),
		MaxCompletionTokens: openai.Int(int64(p.MaxTokens)),
		Tools:               p.Tools,
		ReasoningEffort:     shared.ReasoningEffort(p.Profile.ReasoningEffort),
	}
	var reply strings.Builder
	acc, signatures, err := streamCompletion(
		ctx, client, p.Profile, params, &reply, mute{})
	var out Completion
	if acc != nil {
		out.Usage = ai.UsageFrom(acc)
	}
	if err != nil {
		return out, err
	}
	if len(acc.Choices) == 0 {
		return out, errors.New("model answered with no choice")
	}
	choice := acc.Choices[0]
	if !slices.Contains(completeFinishes, choice.FinishReason) {
		return out, fmt.Errorf(
			"model response ended %q before it was complete",
			choice.FinishReason)
	}
	out.Message = choice.Message
	assistant := choice.Message.ToParam()
	echoThoughtSignatures(assistant.OfAssistant, signatures)
	out.Assistant = assistant
	return out, nil
}

// mute is a Surface that says nothing: Once's words stay in its answer.
type mute struct{}

func (mute) Say(string) {}

func (mute) Run(context.Context, string, map[string]any) (string, error) {
	return "", nil
}
