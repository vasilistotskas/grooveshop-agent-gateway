package chat

import (
	"context"
	"log/slog"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
)

// failTurn logs a turn that failed while the request was still live and
// ends its stream with failure, the error event, worded for a throttle
// when the model provider throttled the turn: the one upstream failure
// the shopper can act on (wait).
func (s *Service) failTurn(
	ctx context.Context, lang string, conv *Conversation, sse *sseWriter,
	failure errorEvent, err error,
) {
	f := modelloop.Describe(err)
	if f.RequestBody != "" {
		s.log.DebugContext(ctx, "chat turn failed request body",
			slog.String("conversation", conv.ID),
			slog.String("upstream_request", f.RequestBody))
	}
	s.log.ErrorContext(ctx, "chat turn failed", append(
		[]any{slog.String("conversation", conv.ID)}, f.Attrs...)...)
	if f.Throttled {
		failure.Message = messageFor(lang, msgRateLimited)
		failure.Code = codeRateLimited
		failure.RetryAfter = f.RetryAfter
	}
	sse.event("error", failure)
}
