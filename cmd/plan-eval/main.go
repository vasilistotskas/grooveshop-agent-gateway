// Command plan-eval measures how well each provider's model reads a design
// into a page plan (the page editor's plan mode). Run by hand, never in CI:
// it calls real providers with real keys, which it reads from the
// environment variables the providers file names.
//
//	plan-eval fetch -targets targets.json -catalogues DIR -out DIR
//	plan-eval run -cases DIR -catalogues DIR -providers providers.json -out DIR
//
// Every case under -cases is sent to every provider that has a key, so a
// real store's page in a case goes to each of them. -max-calls bounds the
// model calls of a run.
//
// -catalogues is a folder of block catalogue files, such as the Django
// repository's src/builder/catalogues. The plan mode's caps are the
// gateway's (BUILDER_REFERENCE_*, BUILDER_ASSISTANT_TURN_TIMEOUT).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ai"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/planeval"
)

const usage = "usage: plan-eval fetch|run [flags]; -h after either lists them"

// What a run writes under its -out.
const (
	resultsFile = "results.json"
	reportFile  = "report.md"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "run":
		return measure(ctx, args[1:], stderr)
	case "fetch":
		return fetch(ctx, args[1:], stderr)
	}
	return errors.New(usage)
}

func measure(ctx context.Context, args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("plan-eval run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	casesDirs := flags.String("cases", "",
		"folders of cases, comma separated; each case goes to every "+
			"provider that has a key")
	maxCalls := flags.Int("max-calls", 40,
		"refuse a run that could make more model calls than this")
	providersFile := flags.String("providers", "", "providers (JSON)")
	catalogues := flags.String("catalogues", "", "folder of block catalogues")
	out := flags.String("out", "", "folder to write to")
	if err := parse(flags, args, "cases", "providers", "catalogues", "out"); err != nil {
		return err
	}
	// The files too: a link under out can lead one into a repository.
	for _, name := range []string{"", resultsFile, reportFile} {
		if err := planeval.OutsideRepository(
			filepath.Join(*out, name)); err != nil {
			return err
		}
	}
	cfg, err := config.LoadPlan()
	if err != nil {
		return err
	}
	providers, err := planeval.LoadProviders(*providersFile)
	if err != nil {
		return err
	}
	var cases []planeval.Case
	for dir := range strings.SplitSeq(*casesDirs, ",") {
		found, err := planeval.LoadCases(dir)
		if err != nil {
			return err
		}
		cases = append(cases, found...)
	}
	// Refused before a provider is paid for what cannot be written.
	if err := os.MkdirAll(*out, 0o750); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	m, runErr := planeval.Run(ctx, cfg, ai.New(false), providers, cases,
		*catalogues, *maxCalls, os.Getenv, log)
	// A run cut short still writes what it paid for.
	return errors.Join(runErr, write(*out, m))
}

func fetch(ctx context.Context, args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("plan-eval fetch", flag.ContinueOnError)
	flags.SetOutput(stderr)
	targets := flags.String("targets", "", "published pages (JSON)")
	catalogues := flags.String("catalogues", "", "folder of block catalogues")
	out := flags.String("out", "", "folder to write to")
	playwright := flags.String("playwright", "playwright",
		"the Playwright CLI command")
	storage := flags.String("load-storage", "",
		"saved browser state for the screenshots")
	wait := flags.Duration("wait", 3*time.Second,
		"wait before each screenshot")
	if err := parse(flags, args, "targets", "catalogues", "out"); err != nil {
		return err
	}
	if err := planeval.OutsideRepository(*out); err != nil {
		return err
	}
	cfg, err := config.LoadPlan()
	if err != nil {
		return err
	}
	list, err := planeval.LoadTargets(*targets)
	if err != nil {
		return err
	}
	return planeval.Fetch(ctx,
		&http.Client{Timeout: cfg.BuilderAssistantTurnTimeout},
		planeval.Playwright(*playwright, *storage, *wait), list,
		*catalogues, *out, planeval.PlanCaps{
			MaxImages:     cfg.BuilderReferenceMaxImages,
			MaxImageBytes: cfg.BuilderReferenceMaxImageBytes,
			MaxEdge:       cfg.BuilderReferenceMaxImageEdge,
			JPEGQuality:   cfg.BuilderReferenceJPEGQuality,
			MaxTextChars:  cfg.BuilderReferencePlanMaxFieldChars})
}

// parse parses args and refuses a missing required flag.
func parse(flags *flag.FlagSet, args []string, required ...string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	for _, name := range required {
		if flags.Lookup(name).Value.String() == "" {
			return fmt.Errorf("plan-eval: -%s is required", name)
		}
	}
	return nil
}

// write puts the report and the raw results, plans included, under out.
// The plans hold the references' texts: keep them out of the repository.
func write(out string, m planeval.Measurement) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return errors.Join(
		os.WriteFile(filepath.Join(out, resultsFile), raw, 0o600),
		os.WriteFile(filepath.Join(out, reportFile),
			[]byte(planeval.Report(m)), 0o600))
}
