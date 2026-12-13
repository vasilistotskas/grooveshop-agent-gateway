// Package builderassistant is the page editor's AI assistant,
// POST /builder/assistant: the storefront's server calls it for a person
// signed in to the store's editor, and it streams the model's words and
// proposed changes back (.claude/rules/builder-assistant-sse.md). The
// model runs on the store's own AI profile (internal/ai) through the
// shared loop (internal/modelloop) with /mcp/admin's page tools
// (adminmcp.Editor), whose every write lands in a copy of the page held
// for the turn: nothing here reaches a Django write route. The person
// keeps a change in the editor, which saves it itself.
package builderassistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// Path is the assistant's route on the store's host. Only the
// storefront's server calls it, in the cluster: no public route leads
// here.
const Path = "/builder/assistant"

// PlanPath is the route of the plan mode, which reads a person's reference
// (.claude/rules/builder-assistant-sse.md). It is a route of its own so
// that the larger body its images need is known before a byte of any
// request is read: every other request is held to the ordinary cap.
const PlanPath = "/builder/assistant/plan"

// QuotaCaller is what the turn quota counts a staff member under
// (ai.Quota): their Django user id.
const QuotaCaller = "staff"

// bridgeClient is the name the bridge's MCP client connects under.
const bridgeClient = "grooveshop-builder-assistant"

// editingRoles are the roles that may edit drafts: Django lets every
// other one read the builder only.
var editingRoles = []string{"admin", "owner", "superuser"}

// Service serves the assistant.
type Service struct {
	cfg    config.Config
	dj     *django.Client
	editor *adminmcp.Editor
	quota  *ai.Quota
	budget *ai.Budget
	ai     *ai.Client
	log    *slog.Logger
	usage  modelloop.Reporter
	// preparing is the slots of the references being prepared at once.
	preparing chan struct{}
	// tools is where the bridge records the calls the tool server refuses
	// for their arguments before a handler runs.
	tools mcptool.Recorder
}

// New builds the assistant. Every model call uses the store's own
// AIProfile from tenant/resolve through internal/ai; opts are passed to
// the AI client (tests route it to a fake model).
func New(
	cfg config.Config, dj *django.Client, editor *adminmcp.Editor,
	quota *ai.Quota, budget *ai.Budget, log *slog.Logger,
	metrics *obs.Metrics, opts ...option.RequestOption,
) *Service {
	return &Service{
		cfg: cfg, dj: dj, editor: editor, quota: quota, budget: budget,
		ai:        ai.New(cfg.AllowLocalWebhooks, opts...),
		log:       log,
		preparing: make(chan struct{}, max(cfg.BuilderReferenceMaxConcurrent, 1)),
		usage: modelloop.Reporter{Budget: budget, Log: log,
			Metrics: metrics, Timeout: cfg.UpstreamTimeout},
		tools: mcptool.Recorder{Server: mcptool.ServerBuilderAssistant,
			Log: log, Metrics: metrics},
	}
}

// Handler serves POST /builder/assistant behind the tenant middleware
// that tops up the store's AI profile.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handle(w, r, false)
	})
}

// PlanHandler serves POST /builder/assistant/plan.
func (s *Service) PlanHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handle(w, r, true)
	})
}

// refusal is the answer to a turn refused before its stream: the
// gateway's {"error"} body with the code the editor acts on.
type refusal struct {
	Error    string `json:"error"`
	Code     string `json:"code"`
	ResetsAt string `json:"resetsAt,omitempty"`
}

func refuse(
	w http.ResponseWriter, status int, lang, code string, resetsAt string,
) {
	refuseWith(w, status, code, messageFor(lang, code), resetsAt)
}

// refuseWith is refuse with a message of its own: one that says which cap
// a reference passed.
func refuseWith(
	w http.ResponseWriter, status int, code, message string, resetsAt ...string,
) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := refusal{Error: message, Code: code}
	if len(resetsAt) > 0 {
		body.ResetsAt = resetsAt[0]
	}
	_ = json.NewEncoder(w).Encode(body)
}

// emptyDraft and emptyI18n are the working copy a plan turn starts from: a
// plan reads no page, only the document's key says what it can hold.
const (
	emptyDraft = `{"settings":{},"sections":{},"order":[]}`
	emptyI18n  = `{}`
)

func (s *Service) handle(w http.ResponseWriter, r *http.Request, plan bool) {
	t, ok := tenant.FromContext(r.Context())
	if !ok {
		refuse(w, http.StatusNotFound, "", codeAssistantUnavailable, "")
		return
	}
	lang := t.DefaultLocale
	if err := ai.ValidateProfile(t.AIProfile); err != nil {
		if t.AIProfile != nil {
			s.log.WarnContext(r.Context(),
				"invalid tenant AI profile; builder assistant disabled",
				slog.String("error", err.Error()))
		}
		refuse(w, http.StatusNotFound, lang, codeAssistantUnavailable, "")
		return
	}
	reqLimits := requestLimits{
		maxBytes:   s.cfg.BuilderAssistantMaxBodyBytes,
		maxHistory: s.cfg.BuilderAssistantMaxHistory,
		plan:       plan,
	}
	// A reference is the heavy part of a plan request: what it takes to
	// read its body and prepare it is bounded per pod, a request waiting
	// for its turn holds nothing yet.
	release := func() {}
	if plan {
		reqLimits.maxBytes = s.cfg.BuilderReferenceMaxBodyBytes
		select {
		case s.preparing <- struct{}{}:
			release = sync.OnceFunc(func() { <-s.preparing })
			defer release()
		case <-r.Context().Done():
			return
		}
	}
	req, err := decodeRequest(w, r, reqLimits)
	if err != nil {
		s.log.InfoContext(r.Context(), "builder assistant request refused",
			slog.String("error", err.Error()))
		refuse(w, http.StatusBadRequest, lang, codeBadRequest, "")
		return
	}
	// Every refusal from here on speaks the editor's language.
	lang = req.Locale
	token, ok := httpmw.AuthToken(r, django.SchemeStaffBearer)
	if !ok || token == "" {
		refuse(w, http.StatusUnauthorized, lang, codeSessionExpired, "")
		return
	}
	// The store's reads ask for the editor's language when the store
	// serves it (the link targets' labels), else the store's default.
	toolLang := t.DefaultLocale
	if t.Serves(req.Locale) {
		toolLang = req.Locale
	}
	ctx := django.WithLanguage(r.Context(), toolLang)
	r = r.WithContext(ctx)

	auth := django.StaffBearer(token)
	staff, ok := s.verify(w, r, t, lang, auth)
	if !ok {
		return
	}
	draft, i18n := json.RawMessage(emptyDraft), json.RawMessage(emptyI18n)
	if req.Document != nil {
		draft, i18n = req.Document.Draft, req.Document.I18n
	}
	turn, err := adminmcp.NewEditorTurn(req.DocumentKey, draft, i18n,
		req.node(), auth, staff.Role)
	if err != nil {
		s.log.InfoContext(ctx, "builder assistant request refused",
			slog.String("error", err.Error()))
		refuse(w, http.StatusBadRequest, lang, codeBadRequest, "")
		return
	}
	// A plan turn reads a reference; a change turn may build from the
	// person's confirmed plan. Both are held to the section types the
	// page can hold, which the store's catalogue says.
	var (
		lim *planLimits
		ref reference
	)
	if req.Mode == modePlan || req.Plan != nil {
		got, ok := s.planLimits(w, r, t, lang, turn)
		if !ok {
			return
		}
		lim = &got
	}
	switch {
	case req.Mode == modePlan:
		var refErr *referenceError
		images, htmlBytes := len(req.References.Images), len(req.References.HTML)
		ref, err = referenceCapsOf(s.cfg).prepare(req.References)
		// What was prepared is in ref: the request's own copies, and the
		// slot, are let go before the model is called.
		req.References.Images, req.References.HTML = nil, ""
		release()
		if err != nil {
			if !errors.As(err, &refErr) {
				refuse(w, http.StatusInternalServerError, lang, codeUnavailable, "")
				return
			}
			// Sizes and the reason only: never the reference.
			s.log.InfoContext(ctx, "builder assistant reference refused",
				slog.String("reason", refErr.reason),
				slog.Int("images", images), slog.Int("html_bytes", htmlBytes))
			refuseWith(w, http.StatusBadRequest, codeReferenceRejected,
				referenceMessage(lang, refErr))
			return
		}
	case req.Plan != nil:
		// The plan is built from as the person sees it: cleaned, then
		// checked.
		*req.Plan = req.Plan.cleaned().normalized()
		if problems := lim.check(*req.Plan); len(problems) > 0 {
			s.log.InfoContext(ctx, "builder assistant plan refused",
				slog.Int("problems", len(problems)))
			refuse(w, http.StatusBadRequest, lang, codeBadRequest, "")
			return
		}
	}
	// A plan turn writes no text of the store's, so it reads no brand guide.
	var guide *django.BuilderBrandGuide
	if req.Mode != modePlan {
		if guide, ok = s.brandGuide(w, r, t, lang, auth); !ok {
			return
		}
	}
	if !s.allow(w, r, t, lang, staff) {
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		refuse(w, http.StatusInternalServerError, lang, codeUnavailable, "")
		return
	}
	sse := &sseWriter{w: w, f: flusher}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	var usage ai.Usage
	if req.Mode == modePlan {
		usage, err = s.runPlan(ctx, t, turn, req, ref, *lim, sse)
	} else {
		usage, err = s.runTurn(ctx, t, turn, guide, req, sse)
	}
	if err != nil {
		s.endFailed(ctx, lang, sse, err)
	} else {
		sse.event("done", struct{}{})
	}
	s.usage.Report(ctx, t.SchemaName, t.AIProfile, ai.FeatureBuilder, usage)
}

// refuseBuilderRead maps a pre-stream Django builder read failure to its
// JSON refusal before any quota turn is spent.
func (s *Service) refuseBuilderRead(
	w http.ResponseWriter, r *http.Request, lang, step string, err error,
) {
	ctx := r.Context()
	switch {
	case errors.Is(err, django.ErrUnauthorized):
		refuse(w, http.StatusUnauthorized, lang, codeSessionExpired, "")
	case errors.Is(err, django.ErrForbidden):
		refuse(w, http.StatusForbidden, lang, codeCannotEdit, "")
	case errors.Is(err, django.ErrThrottled):
		if apiErr, ok := errors.AsType[*django.APIError](err); ok &&
			apiErr.RetryAfter > 0 {
			w.Header().Set("Retry-After",
				strconv.Itoa(httpmw.RetryAfterSeconds(apiErr.RetryAfter)))
		}
		refuse(w, http.StatusTooManyRequests, lang, codeRateLimited, "")
	case ctx.Err() != nil:
		return
	default:
		s.log.ErrorContext(ctx, "builder pre-stream read failed",
			slog.String("step", step), slog.String("error", err.Error()))
		refuse(w, http.StatusServiceUnavailable, lang, codeUnavailable, "")
	}
}

// verify asks Django whose session token is and refuses a turn for no
// session, or for a person whose role may not edit drafts.
func (s *Service) verify(
	w http.ResponseWriter, r *http.Request, t *tenant.Tenant, lang string,
	auth django.Auth,
) (django.BuilderSessionStaff, bool) {
	ctx := r.Context()
	session, err := s.dj.BuilderStaffSession(ctx, t.Domain,
		django.Language(ctx, t.TenantConfig), auth)
	if err != nil {
		s.refuseBuilderRead(w, r, lang, "staff_session", err)
		return django.BuilderSessionStaff{}, false
	}
	if !slices.Contains(editingRoles, session.Staff.Role) {
		refuse(w, http.StatusForbidden, lang, codeCannotEdit, "")
		return django.BuilderSessionStaff{}, false
	}
	return session.Staff, true
}

// brandGuide reads the store's brand guide once before the turn starts.
// Django answers 200 with revision 0 when no guide has been saved yet; any
// error refuses the turn before spending quota.
func (s *Service) brandGuide(
	w http.ResponseWriter, r *http.Request, t *tenant.Tenant, lang string,
	auth django.Auth,
) (*django.BuilderBrandGuide, bool) {
	ctx := r.Context()
	guide, err := s.dj.GetBrandGuide(ctx, t.Domain,
		django.Language(ctx, t.TenantConfig), auth)
	if err != nil {
		s.refuseBuilderRead(w, r, lang, "brand_guide", err)
		return nil, false
	}
	return guide, true
}

// allow checks the store's monthly AI budget, then spends a turn from
// the store's and the staff member's quota, both before any model call.
// The budget comes first, so no refusal costs a turn: an editor retrying
// on an exhausted budget keeps their quota for when it renews. A Redis or
// Django failure refuses the turn.
func (s *Service) allow(
	w http.ResponseWriter, r *http.Request, t *tenant.Tenant, lang string,
	staff django.BuilderSessionStaff,
) bool {
	ctx := r.Context()
	verdict, err := s.budget.Allow(ctx, t.SchemaName)
	if err != nil {
		s.log.ErrorContext(ctx, "builder assistant AI budget check failed",
			slog.String("error", err.Error()))
		refuse(w, http.StatusServiceUnavailable, lang, codeUnavailable, "")
		return false
	}
	if verdict.Exhausted {
		s.log.InfoContext(ctx,
			"builder assistant turn refused by the store's AI budget")
		refuse(w, http.StatusForbidden, lang, codeBudgetExhausted,
			verdict.ResetsAt.Format(time.RFC3339))
		return false
	}
	retryAfter, err := s.quota.Allow(ctx, t.SchemaName,
		strconv.FormatInt(staff.ID, 10), time.Now())
	if err != nil {
		s.log.ErrorContext(ctx, "builder assistant quota check failed",
			slog.String("error", err.Error()))
		refuse(w, http.StatusServiceUnavailable, lang, codeUnavailable, "")
		return false
	}
	if retryAfter > 0 {
		s.log.InfoContext(ctx, "builder assistant turn refused by quota")
		w.Header().Set("Retry-After",
			strconv.Itoa(httpmw.RetryAfterSeconds(retryAfter)))
		refuse(w, http.StatusTooManyRequests, lang, codeRateLimited, "")
		return false
	}
	return true
}

// runTurn runs the model over the page tools on the turn's copy and
// answers the usage of its model calls, failed or not.
func (s *Service) runTurn(
	ctx context.Context, t *tenant.Tenant, turn *adminmcp.EditorTurn,
	guide *django.BuilderBrandGuide, req assistantRequest, sse *sseWriter,
) (ai.Usage, error) {
	// The tools read the turn off the bridge's context, as the chat's
	// read the store off it.
	br, err := modelloop.Connect(adminmcp.WithEditorTurn(ctx, turn),
		s.editor.Server(req.Mode), bridgeClient, s.tools)
	if err != nil {
		return ai.Usage{}, err
	}
	defer br.Close()
	tools, err := br.Tools(ctx, offeredTools(t.Features))
	if err != nil {
		return ai.Usage{}, err
	}

	messages := make(
		[]openai.ChatCompletionMessageParamUnion, 0, len(req.History)+1)
	for _, m := range req.History {
		if m.Role == roleAssistant {
			messages = append(messages, openai.AssistantMessage(m.Text))
		} else {
			messages = append(messages, openai.UserMessage(m.Text))
		}
	}
	messages = append(messages, openai.UserMessage(req.Message))

	// A turn that builds a plan makes a read and a write per section: more
	// calls, and the time for them.
	iterations := s.cfg.BuilderAssistantMaxIterations
	timeout := s.cfg.BuilderAssistantTurnTimeout
	if req.Plan != nil {
		iterations = s.cfg.BuilderReferenceBuildMaxIterations
		timeout = s.cfg.BuilderReferenceBuildTurnTimeout
	}
	res, err := modelloop.Run(ctx, s.ai, modelloop.Params{
		Profile:       t.AIProfile,
		System:        systemPrompt(t, turn, req.Mode, req.Locale, guide, req.Plan),
		Messages:      messages,
		Tools:         tools,
		MaxIterations: iterations,
		MaxTokens:     s.cfg.BuilderAssistantMaxTokens,
		Timeout:       timeout,
		Refusal:       messageFor(req.Locale, msgRefusal),
		Incomplete:    messageFor(req.Locale, msgIncomplete),
	}, &editorSurface{br: br, turn: turn, sse: sse})
	if res.Unanswered != nil {
		s.log.WarnContext(ctx, "builder assistant turn unanswered",
			res.Unanswered.Attrs()...)
	}
	return res.Usage, err
}

// endFailed ends a turn that failed: whoever still reads the stream gets
// the error event, in the editor's language.
func (s *Service) endFailed(
	ctx context.Context, lang string, sse *sseWriter, err error,
) {
	failure := func(code string) errorEvent {
		return errorEvent{Message: messageFor(lang, code), Code: code}
	}
	var unreadable *unreadableError
	switch {
	case errors.As(err, &unreadable) && ctx.Err() == nil:
		// The store's model did not take the images: say so, naming it.
		f := modelloop.Describe(err)
		s.log.WarnContext(ctx,
			"builder assistant model did not take the reference's images",
			f.Attrs...)
		sse.event("error", errorEvent{
			Message: fmt.Sprintf(messageFor(lang, codeReferenceUnreadable),
				unreadable.model),
			Code: codeReferenceUnreadable})
	case errors.Is(err, errPlanInvalid) && ctx.Err() == nil:
		sse.event("error", failure(codePlanInvalid))
	case errors.Is(context.Cause(ctx), httpmw.ErrShuttingDown):
		// The pod is stopping: the editor offers the retry, which another
		// pod serves.
		s.log.InfoContext(ctx, "builder assistant turn cut by shutdown")
		sse.event("error", failure(codeShuttingDown))
	case ctx.Err() != nil:
		// The person stopped or left: nobody reads the stream, and a
		// disconnect is not a server fault.
		s.log.InfoContext(ctx, "builder assistant turn abandoned by client")
	default:
		f := modelloop.Describe(err)
		s.log.ErrorContext(ctx, "builder assistant turn failed", f.Attrs...)
		ev := failure(codeTurnFailed)
		switch {
		case f.Throttled:
			ev = failure(codeRateLimited)
			ev.RetryAfter = f.RetryAfter
		case f.Provider:
			ev = failure(codeProviderError)
		case errors.Is(err, context.DeadlineExceeded):
			ev = failure(codeTurnTimeout)
		}
		sse.event("error", ev)
	}
}

// offeredTools keeps the editor's tools the store's features allow: a
// store that switched product reviews off is offered no review_summary,
// as a feature switched off is off on every surface (its handler would
// refuse the call anyway).
func offeredTools(f django.StoreFeatures) func(name string) bool {
	return func(name string) bool {
		return name != "review_summary" || f.ProductReviews
	}
}
