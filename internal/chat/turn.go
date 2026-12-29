package chat

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/openai/openai-go/v4"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// turnResult is what a turn did. A turn that failed has no text, and
// still says what its tools did to the cart up to there: the store keeps
// a change it accepted.
type turnResult struct {
	// text is the assistant's reply.
	text string
	// cartID is the cart a cart tool's result named; empty when none did.
	cartID string
	// cartMutated: the store accepted a cart change.
	cartMutated bool
	// usage is the summed token count across every model call in the turn.
	usage ai.Usage
}

// runTurn executes one assistant turn: the model looping over the commerce
// tools via the in-process MCP bridge (modelloop.Run), streaming text
// deltas to the client. The loop is bounded by ChatMaxIterations and its
// model calls by ChatTurnTimeout. A turn that fails after a cart change
// reports it in its result, and a retry with the same turnId does not add
// a product twice (mcpsrv.Turn).
func (s *Service) runTurn(
	r *http.Request,
	t *tenant.Tenant,
	conv *Conversation,
	userMessage string,
	sse *sseWriter,
) (turnResult, error) {
	ctx := r.Context()
	lang := django.Language(ctx, t.TenantConfig)

	br, err := newBridge(ctx, s.server, s.tools)
	if err != nil {
		return turnResult{}, fmt.Errorf("chat: bridge: %w", err)
	}
	defer br.close()
	// However the turn ends, it reports the cart as its tools left it.
	result := func(res modelloop.Result) turnResult {
		cartID, mutated := br.cartState()
		return turnResult{
			text: res.Text, cartID: cartID, cartMutated: mutated,
			usage: res.Usage,
		}
	}

	tools, err := br.tools(ctx, t.Features)
	if err != nil {
		return result(modelloop.Result{}),
			fmt.Errorf("chat: list tools: %w", err)
	}

	messages := make(
		[]openai.ChatCompletionMessageParamUnion, 0, len(conv.Turns)+1)
	for _, turn := range conv.Turns {
		if turn.Role == "assistant" {
			messages = append(messages, openai.AssistantMessage(turn.Text))
		} else {
			messages = append(messages, openai.UserMessage(turn.Text))
		}
	}
	messages = append(messages, openai.UserMessage(userMessage))

	guide := s.brandGuide(ctx, t)

	res, err := modelloop.Run(ctx, s.ai, modelloop.Params{
		Profile: t.AIProfile,
		System: systemPrompt(
			t, lang, conv.CartID, django.HasCartToken(ctx), guide),
		Messages:      messages,
		Tools:         tools,
		MaxIterations: s.cfg.ChatMaxIterations,
		MaxTokens:     s.cfg.ChatMaxTokens,
		Timeout:       s.cfg.ChatTurnTimeout,
		Refusal:       messageFor(lang, msgRefusal),
		Incomplete:    messageFor(lang, msgTurnIncomplete),
	}, chatSurface{br: br, sse: sse})
	if res.Unanswered != nil {
		s.log.WarnContext(ctx, "chat turn unanswered",
			res.Unanswered.Attrs()...)
	}
	if err != nil {
		return result(modelloop.Result{Usage: res.Usage}),
			fmt.Errorf("chat: %w", err)
	}
	return result(res), nil
}

// brandGuide returns the store's shoppers'-chat brand guide from the
// per-store cache, or nil when disabled, absent, or unreadable (which is
// logged at warn while the turn proceeds without it).
func (s *Service) brandGuide(
	ctx context.Context, t *tenant.Tenant,
) *django.ChatBrandGuide {
	if s.guides == nil {
		return nil
	}
	guide, err := s.guides.get(ctx, t.SchemaName, t.Domain)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "chat brand guide read failed",
				slog.String("error", err.Error()))
		}
		return nil
	}
	return guide
}

// chatSurface is the chat's side of a turn: the widget's events and the
// bridge's cart and product records.
type chatSurface struct {
	br  *bridge
	sse *sseWriter
}

func (c chatSurface) Say(text string) {
	c.sse.event("delta", map[string]string{"text": text})
}

// Run streams the tool's activity to the widget so waits read as
// progress ("searching products…") instead of dead air, then the products
// its result named.
func (c chatSurface) Run(
	ctx context.Context, name string, input map[string]any,
) (string, error) {
	c.sse.event("tool", map[string]string{"name": name, "status": "running"})
	text, products, failed, err := c.br.call(ctx, name, input)
	if err != nil {
		// The call was cut (the shopper left, the pod is stopping): its
		// step still ends, before the turn's own error.
		c.sse.event("tool", map[string]string{"name": name, "status": "error"})
		return "", err
	}
	status := "done"
	if failed {
		status = "error"
	}
	c.sse.event("tool", map[string]string{"name": name, "status": status})
	if products != nil {
		c.sse.event("products", products)
	}
	return text, nil
}
