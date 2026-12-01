// Package modelloop is the model loop the gateway's AI surfaces share
// (the storefront's chat, the page editor's assistant): streamed
// completions through internal/ai with the store's own profile, the
// model's tool calls run through a surface's in-process MCP server
// (Bridge), and how a provider's failure reads (Failure). What a surface
// says around a tool call, and what it makes of the result, is its own.
package modelloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// maxToolCallsPerIteration bounds how many tool calls one model response
// may execute; each one is a Django round trip on the store's behalf.
const maxToolCallsPerIteration = 8

// completeFinishes are the finish reasons of a response that ended whole:
// tool_calls, and stop, which ends a reply and which Gemini's
// OpenAI-compatible endpoint also sends for a streamed tool call. A
// response that ended any other way (length, content_filter, none at all)
// was cut short.
var completeFinishes = []string{"tool_calls", "stop"}

// Surface is the side of a turn that is a surface's own.
type Surface interface {
	// Say streams the assistant's words to the person.
	Say(text string)
	// Run runs one tool call and answers the text the model is told. An
	// error ends the turn: only a call whose request context ended
	// returns one, a tool's own failure is text.
	Run(ctx context.Context, name string, input map[string]any) (
		string, error)
}

// Params are one turn's.
type Params struct {
	Profile *django.AIProfile
	// System is the turn's system prompt, sent first on every call.
	System string
	// Messages follow it: earlier turns and the person's message.
	Messages []openai.ChatCompletionMessageParamUnion
	Tools    []openai.ChatCompletionToolUnionParam
	// MaxIterations bounds the model calls; the last one is offered no
	// tools.
	MaxIterations int
	MaxTokens     int
	// Timeout, counted from the turn's start, bounds its model calls and
	// when a tool call may start.
	Timeout time.Duration
	// Refusal is said in place of a provider's refusal, and Incomplete
	// when no words reached the person.
	Refusal, Incomplete string
}

// Result is what a turn said and spent. A turn that failed has no text,
// and still reports the usage of its model calls up to there.
type Result struct {
	Text  string
	Usage ai.Usage
	// Unanswered is set when no words reached the person and Incomplete
	// was said in their place: what the last model call returned, for
	// the caller to log.
	Unanswered *Unanswered
}

// Unanswered is how a turn that said Incomplete ended. It goes to the
// log, so it holds nothing the model or the person wrote: tool names
// only when they are among the tools the turn offered, any other only
// counted (a name the model made up can carry a shopper's words).
type Unanswered struct {
	// ModelCalls is how many model calls the turn made.
	ModelCalls int
	// FinishReason is the last call's, as the provider sent it; empty
	// when it sent no choice.
	FinishReason string
	// ToolCalls names the offered tools the last call still asked for,
	// which did not run: on the last iteration, one offered no tools.
	ToolCalls []string
	// UnofferedToolCalls counts the last call's tool calls that named no
	// offered tool.
	UnofferedToolCalls int
}

// Attrs are the log attributes of u.
func (u *Unanswered) Attrs() []any {
	return []any{
		slog.Int("model_calls", u.ModelCalls),
		slog.String("finish_reason", u.FinishReason),
		slog.Any("unrun_tool_calls", u.ToolCalls),
		slog.Int("unoffered_tool_calls", u.UnofferedToolCalls),
	}
}

// Run runs one turn: the model looping over the surface's tools,
// streaming its words through s. Each iteration is one streamed chat
// completion that either finishes with text or requests tool calls.
//
// The turn's deadline bounds its model calls and when a tool call may
// start. A tool call already running keeps ctx and finishes under its
// own Django timeout: cut midway, a change the store accepted would go
// unrecorded.
func Run(
	ctx context.Context, client *ai.Client, p Params, s Surface,
) (Result, error) {
	turnCtx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()

	messages := append([]openai.ChatCompletionMessageParamUnion{
		openai.SystemMessage(p.System)}, p.Messages...)
	var usage ai.Usage
	var reply strings.Builder
	offered := make(map[string]bool, len(p.Tools))
	for _, tool := range p.Tools {
		if f := tool.OfFunction; f != nil {
			offered[f.Function.Name] = true
		}
	}
	ending := Unanswered{}
	for iteration := range p.MaxIterations {
		last := iteration == p.MaxIterations-1
		ending = Unanswered{ModelCalls: iteration + 1}
		params := openai.ChatCompletionNewParams{
			Messages:            messages,
			MaxCompletionTokens: openai.Int(int64(p.MaxTokens)),
		}
		// The last iteration must answer in prose: tool calls requested
		// there would run (a change included) with their results never
		// shown to the model or the person. So it is offered no tools at
		// all: Gemini's OpenAI-compatible endpoint ignores tool_choice
		// "none" and asks for a tool anyway (2026-12-01, a turn left
		// unanswered), and both it and Anthropic's answer a history of
		// tool calls with no tools declared. A provider that returns
		// tool calls anyway is not obeyed (below).
		if !last {
			params.Tools = p.Tools
		} else if iteration > 0 {
			// Offered no tools after rounds of them, Claude can end the
			// turn with no text at all (2026-12-01, the editor's
			// assistant after nine rounds): the person sees nothing of
			// what was done. Told in this call's system prompt that it has
			// no steps left, Gemini and Claude both answer in prose
			// (measured 2026-12-01, 3 of 3 each). The system prompt, not
			// a user message after the tool results: Mistral refuses a
			// user message right after a tool message. It goes to this
			// call only, never into the stored conversation.
			params.Messages = append([]openai.ChatCompletionMessageParamUnion{
				openai.SystemMessage(p.System + "\n\n" + lastCallInstruction),
			}, messages[1:]...)
		}
		params.ReasoningEffort = shared.ReasoningEffort(p.Profile.ReasoningEffort)

		acc, signatures, err := streamCompletion(
			turnCtx, client, p.Profile, params, &reply, s)
		usage = usage.Add(ai.UsageFrom(acc))
		if err != nil {
			return Result{Usage: usage}, err
		}
		if len(acc.Choices) == 0 {
			break
		}
		msg := acc.Choices[0].Message
		ending.FinishReason = acc.Choices[0].FinishReason
		for _, call := range msg.ToolCalls {
			if offered[call.Function.Name] {
				ending.ToolCalls = append(ending.ToolCalls, call.Function.Name)
			} else {
				ending.UnofferedToolCalls++
			}
		}

		if msg.Refusal != "" {
			s.Say(p.Refusal)
			reply.Reset()
			reply.WriteString(p.Refusal)
			break
		}
		// A response cut short (its token cap, a content filter, a stream
		// that ended with no finish) can hold a whole-looking call the
		// model never finished deciding on, and words cut mid-sentence:
		// none of its calls run and the turn fails, on the last iteration
		// too. Read as a finished reply, an editor turn that Gemini's token
		// cap cut before any words told the person it "needed more steps"
		// (measured 2026-12-01).
		if reason := acc.Choices[0].FinishReason; !slices.Contains(
			completeFinishes, reason) {
			return Result{Usage: usage}, fmt.Errorf(
				"model response ended %q before it was complete", reason)
		}
		if len(msg.ToolCalls) == 0 {
			break
		}
		if last {
			break
		}

		assistant := msg.ToParam()
		echoThoughtSignatures(assistant.OfAssistant, signatures)
		messages = append(messages, assistant)
		messages, err = runToolCalls(ctx, turnCtx, msg.ToolCalls, messages, s)
		if err != nil {
			return Result{Usage: usage}, err
		}
	}

	// The model can exhaust the iteration budget still asking for tools, or
	// return an empty final message: either way no prose reached the
	// person. Say so instead of leaving an empty bubble.
	if reply.Len() == 0 {
		s.Say(p.Incomplete)
		reply.WriteString(p.Incomplete)
		return Result{Text: reply.String(), Usage: usage,
			Unanswered: &ending}, nil
	}
	return Result{Text: reply.String(), Usage: usage}, nil
}

// streamCompletion streams one chat completion: each text delta is
// added to reply and said. Text that follows an earlier call's words
// starts a new paragraph: a model that writes a line before its tool calls
// and answers after them would otherwise run the two together
// ("…availability.The two…", measured on Claude 2026-12-01). It returns
// the accumulated completion and the Gemini thought signatures of its tool
// calls.
func streamCompletion(
	ctx context.Context,
	client *ai.Client,
	profile *django.AIProfile,
	params openai.ChatCompletionNewParams,
	reply *strings.Builder,
	s Surface,
) (*openai.ChatCompletionAccumulator, map[int]string, error) {
	stream, err := client.NewStreaming(ctx, profile, params)
	if err != nil {
		return nil, nil, err
	}
	acc := openai.ChatCompletionAccumulator{}
	// Gemini 3 models attach a per-tool-call
	// ``extra_content.google.thought_signature`` that MUST be echoed
	// back on the assistant message — omitting it is a hard 400.
	// It's a non-standard field, so it only survives via the raw
	// extra-fields channel; keyed by tool-call index.
	signatures := map[int]string{}
	indexes := toolCallIndexes{byID: map[string]int64{}}
	spoke := false
	for stream.Next() {
		chunk := stream.Current()
		indexes.assign(&chunk)
		// A rejected chunk (a foreign id, an out-of-range index) is
		// dropped by the accumulator, tool calls included — the turn
		// would act on a partial request.
		if !acc.AddChunk(chunk) {
			_ = stream.Close()
			// The usage counted so far is still reported; the error keeps
			// the partial request's tool calls from running.
			return &acc, nil, errors.New(
				"model stream sent a chunk that cannot be accumulated")
		}
		if len(chunk.Choices) > 0 {
			if delta := chunk.Choices[0].Delta.Content; delta != "" {
				if !spoke && reply.Len() > 0 {
					reply.WriteString(paragraphBreak)
					s.Say(paragraphBreak)
				}
				spoke = true
				reply.WriteString(delta)
				s.Say(delta)
			}
			for _, tc := range chunk.Choices[0].Delta.ToolCalls {
				if raw := tc.JSON.ExtraFields["extra_content"].Raw(); raw != "" {
					signatures[int(tc.Index)] = raw
				}
			}
		}
	}
	if err := stream.Err(); err != nil {
		return &acc, nil, err
	}
	return &acc, signatures, nil
}

// paragraphBreak separates the words of one model call from an earlier
// call's: a blank line, a paragraph break in Markdown and in plain text
// alike.
const paragraphBreak = "\n\n"

// lastCallInstruction is what a turn's last model call is told after
// rounds of tool calls: it has no tools left, and must answer.
const lastCallInstruction = "You have no steps left and no tools: answer " +
	"now, in prose and in the language of this conversation, from what the " +
	"tools returned above. Say what you did, and what is left undone."

// toolCallIndexes gives every streamed tool call its own index, by its
// id. Gemini's OpenAI-compatible endpoint streams each call of a parallel
// batch as one whole delta with no index (measured 2026-12-01). The
// accumulator reads a missing index as 0 and appends the second call's
// name and arguments to the first's ("get_product_reviewsget_product_
// reviews"): a call no tool answers, which the provider then refuses as an
// invalid argument when the turn sends it back. A delta that names its
// index keeps it; a call that names none takes the next index no call
// holds, so a stream that mixes the two never gives two calls one index,
// and a later delta of it that names neither id nor index continues it.
type toolCallIndexes struct {
	byID    map[string]int64
	next    int64
	current int64
}

func (x *toolCallIndexes) assign(chunk *openai.ChatCompletionChunk) {
	for c := range chunk.Choices {
		calls := chunk.Choices[c].Delta.ToolCalls
		for i := range calls {
			tc := &calls[i]
			switch {
			case tc.JSON.Index.Valid():
				if tc.ID != "" {
					x.byID[tc.ID] = tc.Index
				}
				x.next = max(x.next, tc.Index+1)
			case tc.ID == "":
				tc.Index = x.current
			default:
				index, seen := x.byID[tc.ID]
				if !seen {
					index = x.next
					x.byID[tc.ID] = index
					x.next++
				}
				tc.Index = index
			}
			x.current = tc.Index
		}
	}
}

// echoThoughtSignatures puts back on the assistant message the thought
// signature each of its tool calls was streamed with (streamCompletion).
func echoThoughtSignatures(
	a *openai.ChatCompletionAssistantMessageParam, signatures map[int]string,
) {
	if a == nil {
		return
	}
	for i := range a.ToolCalls {
		raw, ok := signatures[i]
		if !ok {
			continue
		}
		if f := a.ToolCalls[i].OfFunction; f != nil {
			f.SetExtraFields(map[string]any{
				"extra_content": json.RawMessage(raw),
			})
		}
	}
}

// runToolCalls runs one response's tool calls in order and appends the
// tool message answering each to messages. A call runs on ctx; turnCtx,
// the turn's deadline, only decides whether the next one may start.
func runToolCalls(
	ctx, turnCtx context.Context,
	calls []openai.ChatCompletionMessageToolCallUnion,
	messages []openai.ChatCompletionMessageParamUnion,
	s Surface,
) ([]openai.ChatCompletionMessageParamUnion, error) {
	for i, tc := range calls {
		// The turn fails here, and a surface keeps none of its messages,
		// so the tool calls left unanswered reach no later request.
		if err := turnCtx.Err(); err != nil {
			return nil, fmt.Errorf("turn ended before tool %s: %w",
				tc.Function.Name, err)
		}
		// Every tool call id needs its tool message, so the excess is
		// answered with an error rather than dropped.
		if i >= maxToolCallsPerIteration {
			messages = append(messages, openai.ToolMessage(
				"ERROR: too many tool calls at once; make at most "+
					strconv.Itoa(maxToolCallsPerIteration)+
					" per step", tc.ID))
			continue
		}
		input := map[string]any{}
		if args := tc.Function.Arguments; args != "" {
			if err := json.Unmarshal([]byte(args), &input); err != nil {
				messages = append(messages, openai.ToolMessage(
					"ERROR: invalid tool arguments", tc.ID))
				continue
			}
		}
		text, err := s.Run(ctx, tc.Function.Name, input)
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", tc.Function.Name, err)
		}
		messages = append(messages, openai.ToolMessage(text, tc.ID))
	}
	return messages, nil
}
