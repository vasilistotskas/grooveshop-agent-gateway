package builderassistant

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/adminmcp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// The plan mode run outside a request, for its quality set
// (cmd/plan-eval): the same reference preparation, prompt, tool, checks and
// repair as a plan turn, with no session, quota, budget or stream.

// Plan is a checked page plan, as the plan event carries it.
type (
	Plan          = pagePlan
	PlanSection   = planSection
	PlanUnmatched = planUnmatched
)

// ErrPlanInvalid: the model's plan failed the gateway's checks, and so did
// its one repair.
var ErrPlanInvalid = errPlanInvalid

// PlanImage is one image of a reference: PNG or JPEG bytes.
type PlanImage struct {
	MediaType string
	Data      []byte
}

// PlanCase is what one plan is made from.
type PlanCase struct {
	StoreName, Domain string
	// DocumentKey is the page planned for; Types are the section types it
	// can hold (adminmcp.SectionTypesIn).
	DocumentKey  string
	Types        []adminmcp.SectionType
	Locale       string
	Message      string
	Images       []PlanImage
	HTML         string
	TextsAreMine bool
}

// PlanRun is one plan made: Usage counts its calls, failed or not, and
// Repaired says the first answer did not pass the checks.
type PlanRun struct {
	Plan     Plan
	Usage    ai.Usage
	Repaired bool
}

// RunPlan makes the plan of c with profile, as a plan turn does under cfg.
func RunPlan(
	ctx context.Context, cfg config.Config, client *ai.Client,
	profile *django.AIProfile, c PlanCase, log *slog.Logger,
) (PlanRun, error) {
	if err := ai.ValidateProfile(profile); err != nil {
		return PlanRun{}, err
	}
	refs := &references{HTML: c.HTML, TextsAreMine: c.TextsAreMine}
	for _, img := range c.Images {
		refs.Images = append(refs.Images, referenceImage{
			MediaType: img.MediaType,
			Data:      base64.StdEncoding.EncodeToString(img.Data)})
	}
	ref, err := referenceCapsOf(cfg).prepare(refs)
	if err != nil {
		return PlanRun{}, fmt.Errorf("builderassistant: reference: %w", err)
	}
	turn, err := adminmcp.NewEditorTurn(c.DocumentKey,
		json.RawMessage(emptyDraft), json.RawMessage(emptyI18n), "",
		django.Auth{}, "")
	if err != nil {
		return PlanRun{}, err
	}
	s := &Service{cfg: cfg, ai: client, log: log}
	call := s.newPlanCall(
		&tenant.Tenant{
			StoreName: c.StoreName,
			AIProfile: profile,
			Domain:    c.Domain,
		},
		turn,
		assistantRequest{Locale: c.Locale, Message: c.Message,
			References: refs},
		ref,
		planLimits{types: c.Types,
			maxItems:      cfg.BuilderReferencePlanMaxItems,
			maxFieldChars: cfg.BuilderReferencePlanMaxFieldChars},
	)
	ctx, cancel := context.WithTimeout(ctx, cfg.BuilderAssistantTurnTimeout)
	defer cancel()
	plan, usage, err := call.run(ctx)
	out := PlanRun{Plan: plan, Usage: usage, Repaired: call.repaired}
	if err != nil {
		return out, err
	}
	out.Plan.TextsAreMine = c.TextsAreMine
	return out, nil
}
