package builderassistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/shared"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// The plan mode (.claude/rules/builder-assistant-sse.md): one model call
// reads a person's reference into a page plan through a single tool,
// propose_page_plan, which writes nothing. The gateway checks the plan
// itself (a provider's compatibility layer need not enforce a tool's
// schema), gives the model one repair attempt, and streams the plan for
// the person to confirm. The change turn then builds from the confirmed
// plan.

// proposePlan is the plan mode's only tool.
const proposePlan = "propose_page_plan"

// modePlan reads a reference into a plan; the other modes are
// adminmcp's.
const modePlan = "plan"

// pagePlan is what the model proposes and the person confirms: the
// sections of the page in order, and what the reference shows that no
// block type can.
type pagePlan struct {
	// TextsAreMine: the person said the reference's texts are theirs to
	// copy. Set by the gateway, never by the model.
	TextsAreMine bool            `json:"textsAreMine"`
	Sections     []planSection   `json:"sections"`
	Unmatched    []planUnmatched `json:"unmatched"`
}

type planSection struct {
	// Type is a block type the page may hold as a top-level section.
	Type string `json:"type"`
	// Intent is what the section is for and shows in the reference.
	Intent string `json:"intent"`
	// TextsSeen are the reference's texts for this part, as written.
	TextsSeen []string `json:"textsSeen"`
	// LayoutNotes say how the part is laid out.
	LayoutNotes string `json:"layoutNotes"`
}

type planUnmatched struct {
	What string `json:"what"`
	Why  string `json:"why"`
}

// planLimits are what a plan may be: the sections the page may hold and
// the types it may hold them as, and the caps on the model's lists and
// texts (config).
type planLimits struct {
	types         []adminmcp.SectionType
	maxSections   int
	maxItems      int
	maxFieldChars int
}

// sectionCap is the most sections a plan may hold: the store's limit on a
// document's sections (0 when the catalogue states none, as the write tools
// read it) and the plan's own cap, whichever is lower.
func (l planLimits) sectionCap() int {
	if l.maxSections <= 0 {
		return l.maxItems
	}
	return min(l.maxSections, l.maxItems)
}

func (l planLimits) allows(blockType string) bool {
	return slices.ContainsFunc(l.types, func(t adminmcp.SectionType) bool {
		return t.Type == blockType
	})
}

// check answers every way p breaks its limits, each as a line the model
// can act on (and the log can hold: they quote no text of the plan).
func (l planLimits) check(p pagePlan) []string {
	var problems []string
	field := func(path, value string, required bool) {
		switch n := utf8.RuneCountInString(strings.TrimSpace(value)); {
		case n == 0 && required:
			problems = append(problems, path+" is empty")
		case utf8.RuneCountInString(value) > l.maxFieldChars:
			problems = append(problems, fmt.Sprintf(
				"%s is longer than %d characters", path, l.maxFieldChars))
		}
	}
	if len(p.Sections)+len(p.Unmatched) == 0 {
		problems = append(problems,
			"the plan holds no section and no unmatched part")
	}
	if len(p.Sections) > l.sectionCap() {
		problems = append(problems, fmt.Sprintf(
			"sections holds %d entries; at most %d", len(p.Sections),
			l.sectionCap()))
	}
	for i, s := range p.Sections {
		at := fmt.Sprintf("sections[%d]", i)
		if !l.allows(s.Type) {
			problems = append(problems, fmt.Sprintf(
				"%s.type %q is not a section type this page can hold; "+
					"use one of the listed types, or put the part in unmatched",
				at, s.Type))
		}
		field(at+".intent", s.Intent, true)
		field(at+".layoutNotes", s.LayoutNotes, false)
		if len(s.TextsSeen) > l.maxItems {
			problems = append(problems, fmt.Sprintf(
				"%s.textsSeen holds %d entries; at most %d", at,
				len(s.TextsSeen), l.maxItems))
		}
		for j, seen := range s.TextsSeen {
			field(fmt.Sprintf("%s.textsSeen[%d]", at, j), seen, true)
		}
	}
	if len(p.Unmatched) > l.maxItems {
		problems = append(problems, fmt.Sprintf(
			"unmatched holds %d entries; at most %d", len(p.Unmatched),
			l.maxItems))
	}
	for i, u := range p.Unmatched {
		at := fmt.Sprintf("unmatched[%d]", i)
		field(at+".what", u.What, true)
		field(at+".why", u.Why, true)
	}
	return problems
}

// normalized gives p lists that are never null.
func (p pagePlan) normalized() pagePlan {
	if p.Sections == nil {
		p.Sections = []planSection{}
	}
	for i := range p.Sections {
		if p.Sections[i].TextsSeen == nil {
			p.Sections[i].TextsSeen = []string{}
		}
	}
	if p.Unmatched == nil {
		p.Unmatched = []planUnmatched{}
	}
	return p
}

// cleaned is p with every text as a person reads it: what they cannot see
// (zero-width and tag characters, variation selectors) dropped and white
// space collapsed, whoever wrote it, so a plan is confirmed as it will be
// built from.
func (p pagePlan) cleaned() pagePlan {
	out := pagePlan{TextsAreMine: p.TextsAreMine}
	for _, s := range p.Sections {
		seen := make([]string, len(s.TextsSeen))
		for i, t := range s.TextsSeen {
			seen[i] = cleanedText(t)
		}
		out.Sections = append(out.Sections, planSection{
			Type: s.Type, Intent: cleanedText(s.Intent),
			TextsSeen: seen, LayoutNotes: cleanedText(s.LayoutNotes)})
	}
	for _, u := range p.Unmatched {
		out.Unmatched = append(out.Unmatched, planUnmatched{
			What: cleanedText(u.What), Why: cleanedText(u.Why)})
	}
	return out
}

// decodePlan reads a plan: one JSON object of known fields.
func decodePlan(raw []byte) (pagePlan, error) {
	var p pagePlan
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return pagePlan{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return pagePlan{}, errors.New("more than one JSON value")
	}
	return p.cleaned().normalized(), nil
}

// planTool is propose_page_plan for a page that can hold l.types. The
// schema states what the plan is, with the types as an enum; the gateway
// checks the arguments itself all the same (planLimits.check).
func planTool(l planLimits) openai.ChatCompletionToolUnionParam {
	names := make([]string, len(l.types))
	for i, t := range l.types {
		names[i] = t.Type
	}
	str := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	list := func(description string, item map[string]any) map[string]any {
		return map[string]any{"type": "array", "description": description,
			"items": item}
	}
	object := func(props map[string]any) map[string]any {
		required := make([]string, 0, len(props))
		for k := range props {
			required = append(required, k)
		}
		slices.Sort(required)
		return map[string]any{"type": "object", "properties": props,
			"required": required, "additionalProperties": false}
	}
	return openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
		Name: proposePlan,
		Description: openai.String("Propose the page's plan: its " +
			"sections in page order, and the parts of the reference no " +
			"listed type can show. Writes nothing; the person confirms the " +
			"plan first. Call it once."),
		Parameters: shared.FunctionParameters{
			"type": "object",
			"properties": map[string]any{
				"sections": list(fmt.Sprintf("The page's sections, top to "+
					"bottom, at most %d.", l.sectionCap()),
					object(map[string]any{
						"type": map[string]any{"type": "string",
							"enum":        names,
							"description": "The section's block type."},
						"intent": str("One sentence: what this section is " +
							"for and what it shows in the reference."),
						"textsSeen": list(fmt.Sprintf("The reference's own "+
							"texts in this part, as written, at most %d of "+
							"up to %d characters; empty when there are none.",
							l.maxItems, l.maxFieldChars), str("One text.")),
						"layoutNotes": str("One sentence on how the part is " +
							"laid out: columns, which side the picture is " +
							"on, background tone, how many cards."),
					})),
				"unmatched": list(fmt.Sprintf("The parts of the reference "+
					"no listed type can show, at most %d; empty when every "+
					"part has a type.", l.maxItems),
					object(map[string]any{
						"what": str("What the part is."),
						"why":  str("Why no listed type can show it."),
					})),
			},
			"required":             []string{"sections", "unmatched"},
			"additionalProperties": false,
		},
	})
}

// The failures of a plan turn the editor tells apart
// (.claude/rules/builder-assistant-sse.md).
var (
	// errPlanInvalid: the model's plan failed the gateway's checks, and so
	// did its one repair.
	errPlanInvalid = errors.New("builderassistant: plan invalid after repair")
)

// unreadableError: the store's model did not take the reference's images.
type unreadableError struct{ model string }

func (e *unreadableError) Error() string {
	return "builderassistant: the model did not take the reference's images"
}

// providerRefusedImages is the status a provider answers a request it
// cannot take images in: 400. OpenAI answers an image part sent to a model
// without vision "Invalid content type. image_url is only supported by
// certain models" (community.openai.com, "Invalid content type. image_url
// is only supported by certain models") and Cerebras "Model {model} does
// not support image inputs" (inference-docs.cerebras.ai/support/error),
// both 400. Mistral's 422 is its generic schema validation
// (docs.mistral.ai/resources/error-glossary), no evidence it means images,
// so it is not read this way. Only a request that carries images is read
// as a refusal of them, and the provider's own answer is logged for
// whoever triages it.
const providerRefusedImages = http.StatusBadRequest

// planCall is the model's side of a plan turn: the one call that reads the
// reference, and the one repair of a plan that fails the checks. It
// answers the usage of its calls, failed or not.
type planCall struct {
	client  *ai.Client
	profile *django.AIProfile
	system  string
	// first is the person's message with the images; text is the same
	// without them, which is all the repair carries.
	first, text openai.ChatCompletionMessageParamUnion
	hasImages   bool
	limits      planLimits
	maxTokens   int
	timeout     time.Duration
	log         *slog.Logger
	// repaired: the first answer failed the checks and the repair was
	// asked.
	repaired bool
}

// run answers the checked plan. Its model calls are logged by size only.
func (c *planCall) run(ctx context.Context) (pagePlan, ai.Usage, error) {
	tools := []openai.ChatCompletionToolUnionParam{planTool(c.limits)}
	call := func(messages ...openai.ChatCompletionMessageParamUnion) (
		modelloop.Completion, error,
	) {
		return modelloop.Once(ctx, c.client, modelloop.OnceParams{
			Profile: c.profile, System: c.system, Messages: messages,
			Tools: tools, MaxTokens: c.maxTokens, Timeout: c.timeout,
		})
	}
	var usage ai.Usage

	first, err := call(c.first)
	usage = usage.Add(first.Usage)
	if err != nil {
		return pagePlan{}, usage, c.classify(err, c.hasImages)
	}
	plan, problems := c.read(first.Message)
	if len(problems) == 0 {
		return plan, usage, nil
	}
	c.log.InfoContext(ctx, "builder assistant plan repaired",
		slog.Int("problems", len(problems)))
	c.repaired = true

	// The repair is text only: the images are not sent again, the problems
	// are about the plan's shape.
	repair := []openai.ChatCompletionMessageParamUnion{c.text}
	calls := first.Message.ToolCalls
	if len(calls) > 0 || first.Message.Content != "" {
		// What the model said of the reference is all the repair has of
		// it: the images are not sent again.
		repair = append(repair, first.Assistant)
	}
	if len(calls) > 0 {
		for _, tc := range calls {
			repair = append(repair, openai.ToolMessage(
				"ERROR: "+strings.Join(problems, "; ")+". Call "+
					proposePlan+" again with the corrected plan.", tc.ID))
		}
	} else {
		repair = append(repair, openai.UserMessage("You did not call "+
			proposePlan+" with a valid plan: "+strings.Join(problems, "; ")+
			". Call it now."))
	}
	second, err := call(repair...)
	usage = usage.Add(second.Usage)
	if err != nil {
		// The repair carries no image, so its refusal is not one of them.
		return pagePlan{}, usage, c.classify(err, false)
	}
	plan, problems = c.read(second.Message)
	if len(problems) > 0 {
		c.log.InfoContext(ctx, "builder assistant plan refused",
			slog.Int("problems", len(problems)))
		return pagePlan{}, usage, errPlanInvalid
	}
	return plan, usage, nil
}

// classify says what a failed call means: a provider that refuses a
// request carrying images (withImages) has not read them.
func (c *planCall) classify(err error, withImages bool) error {
	if f := modelloop.Describe(err); withImages && f.Provider &&
		f.Status == providerRefusedImages {
		return errors.Join(&unreadableError{model: c.profile.Model}, err)
	}
	return err
}

// read is the plan a model answer proposes, or what is wrong with it.
func (c *planCall) read(msg openai.ChatCompletionMessage) (pagePlan, []string) {
	var calls []openai.ChatCompletionMessageToolCallUnion
	for _, tc := range msg.ToolCalls {
		if tc.Function.Name == proposePlan {
			calls = append(calls, tc)
		}
	}
	if len(calls) != 1 {
		return pagePlan{}, []string{"call " + proposePlan + " exactly once"}
	}
	plan, err := decodePlan([]byte(calls[0].Function.Arguments))
	if err != nil {
		return pagePlan{}, []string{"the arguments are not a plan of the " +
			"shape the tool takes (sections and unmatched, each entry with " +
			"exactly the fields it lists)"}
	}
	if problems := c.limits.check(plan); len(problems) > 0 {
		return pagePlan{}, problems
	}
	return plan, nil
}

// planLimits reads what the turn's page can hold from the store's
// catalogue, before the stream: a failure is refused as any builder read
// is.
func (s *Service) planLimits(
	w http.ResponseWriter, r *http.Request, t *tenant.Tenant, lang string,
	turn *adminmcp.EditorTurn,
) (planLimits, bool) {
	types, maxSections, err := s.editor.SectionTypes(r.Context(), t, turn)
	if err != nil {
		s.refuseBuilderRead(w, r, lang, "catalogue", err)
		return planLimits{}, false
	}
	return planLimits{
		types:         types,
		maxSections:   maxSections,
		maxItems:      s.cfg.BuilderReferencePlanMaxItems,
		maxFieldChars: s.cfg.BuilderReferencePlanMaxFieldChars,
	}, true
}

// runPlan makes the plan of a reference in one model call (and the one
// repair of a plan that fails the checks) and streams it. It writes
// nothing; the person confirms the plan, and a change turn builds it.
func (s *Service) runPlan(
	ctx context.Context, t *tenant.Tenant, turn *adminmcp.EditorTurn,
	req assistantRequest, ref reference, lim planLimits, sse *sseWriter,
) (ai.Usage, error) {
	// Its calls share one deadline: a repaired plan is not given the turn's
	// time twice.
	ctx, cancel := context.WithTimeout(ctx, s.cfg.BuilderAssistantTurnTimeout)
	defer cancel()
	call := s.newPlanCall(t, turn, req, ref, lim)
	sse.event("tool", toolEvent{Name: proposePlan, Status: toolRunning})
	plan, usage, err := call.run(ctx)
	if err != nil {
		sse.event("tool", toolEvent{Name: proposePlan, Status: toolError})
		return usage, err
	}
	plan.TextsAreMine = req.References.TextsAreMine
	sse.event("tool", toolEvent{Name: proposePlan, Status: toolDone})
	sse.event("plan", plan)
	return usage, nil
}

// newPlanCall is the model call of a plan of req's prepared reference.
func (s *Service) newPlanCall(
	t *tenant.Tenant, turn *adminmcp.EditorTurn, req assistantRequest,
	ref reference, lim planLimits,
) *planCall {
	mine := req.References.TextsAreMine
	parts := []openai.ChatCompletionContentPartUnionParam{
		openai.TextContentPart(referenceText(req.Message, ref, mine))}
	for _, img := range ref.images {
		parts = append(parts, openai.ImageContentPart(
			openai.ChatCompletionContentPartImageImageURLParam{URL: img}))
	}
	// The repair is the same request without its images.
	textOnly := referenceText(req.Message, reference{outline: ref.outline}, mine)
	if len(ref.images) > 0 {
		textOnly += "\nThe images are not attached again: correct the " +
			"plan's problems from what you read in them.\n"
	}
	return &planCall{
		client: s.ai, profile: t.AIProfile,
		system:    planSystemPrompt(t, turn, req.Locale, lim),
		first:     openai.UserMessage(parts),
		text:      openai.UserMessage(textOnly),
		hasImages: len(ref.images) > 0,
		limits:    lim,
		maxTokens: s.cfg.BuilderReferencePlanMaxTokens,
		timeout:   s.cfg.BuilderAssistantTurnTimeout,
		log:       s.log,
	}
}
