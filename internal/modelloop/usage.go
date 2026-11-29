package modelloop

import (
	"context"
	"log/slog"
	"time"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

// Reporter records what a surface's turns spent in the store's monthly
// AI token budget.
type Reporter struct {
	Budget *ai.Budget
	Log    *slog.Logger
	// Metrics counts a failed report (nil counts nothing).
	Metrics *obs.Metrics
	// Timeout bounds the report: the Django client's UPSTREAM_TIMEOUT.
	Timeout time.Duration
}

// Report records a turn's summed token usage as feature, after the
// turn's last event is written so it adds no latency to the answer, on a
// context the person's hang-up and the shutdown cannot end, bounded by
// Timeout. A turn that spent nothing reports nothing; a failure is logged
// at error and counted.
func (r Reporter) Report(
	ctx context.Context, schema string, profile *django.AIProfile,
	feature string, usage ai.Usage,
) {
	if usage.PromptTokens+usage.CompletionTokens <= 0 {
		return
	}
	r.Log.DebugContext(ctx, "turn model usage",
		slog.String("feature", feature),
		slog.String("provider", profile.Provider),
		slog.String("model", profile.Model),
		slog.Int64("prompt_tokens", usage.PromptTokens),
		slog.Int64("completion_tokens", usage.CompletionTokens),
		slog.Int64("total_tokens", usage.TotalTokens))
	reportCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), r.Timeout)
	defer cancel()
	if err := r.Budget.Record(reportCtx, schema, feature, profile.Model,
		usage); err != nil {
		r.Log.ErrorContext(ctx, "AI usage report failed",
			slog.String("feature", feature),
			slog.String("error", err.Error()))
		if r.Metrics != nil {
			r.Metrics.AIUsageReportFailures.Inc()
		}
	}
}
