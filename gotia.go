//go:build go1.27

// Package gotia provides a Go 1.27+ test-impact analyser for pull requests,
// a line-level branch/mutation assertion explainer, and a CI shadow-mode auditor.
package gotia

import (
	"github.com/ivanvanderbyl/gotia/internal/audit"
	"github.com/ivanvanderbyl/gotia/internal/explain"
	"github.com/ivanvanderbyl/gotia/internal/factcache"
	"github.com/ivanvanderbyl/gotia/internal/model"
	"github.com/ivanvanderbyl/gotia/internal/selector"
)

type (
	DecisionKind      = model.DecisionKind
	FallbackReason    = model.FallbackReason
	CandidateDecision = model.CandidateDecision
	PackageExecution  = model.PackageExecution
	TestPlan          = model.TestPlan
	PlanStats         = model.PlanStats
	ExplainVerdict    = model.ExplainVerdict
	ExplainReport     = model.ExplainReport
	MutationOutcome   = model.MutationOutcome
	ShadowAuditReport = audit.ShadowAuditReport
	OmittedFailure    = audit.OmittedFailure
	ResourceTiming    = audit.ResourceTiming
)

const (
	RunTest         = model.RunTest
	RunSuiteMethod  = model.RunSuiteMethod
	RunSuiteAll     = model.RunSuiteAll
	RunPackage      = model.RunPackage
	SkipUnreachable = model.SkipUnreachable
	SkipOutsideCone = model.SkipOutsideCone

	FallbackNone                 = model.FallbackNone
	FallbackExternalModUpgrade   = model.FallbackExternalModUpgrade
	FallbackInitOrGlobalChanged  = model.FallbackInitOrGlobalChanged
	FallbackBuildOrEmbedChanged  = model.FallbackBuildOrEmbedChanged
	FallbackSuiteLifecycleChange = model.FallbackSuiteLifecycleChange
	FallbackDynamicUncertainty   = model.FallbackDynamicUncertainty
	FallbackScanIncomplete       = model.FallbackScanIncomplete
	FallbackDeletedOrNonGoFile   = model.FallbackDeletedOrNonGoFile

	VerdictUnreachableStatic = model.VerdictUnreachableStatic
	VerdictReachableUnobs    = model.VerdictReachableUnobs
	VerdictObservedWeak      = model.VerdictObservedWeak
	VerdictVerifiedStrong    = model.VerdictVerifiedStrong
	VerdictUnsupported       = model.VerdictUnsupported
)

// PlanOptions configures a base-vs-head PR test-impact analysis run.
type PlanOptions struct {
	BaseDir    string
	HeadDir    string
	BaseRev    string
	HeadRev    string
	BuildFlags []string
}

// BuildPlan computes a conservative machine-readable TestPlan between BaseDir and HeadDir,
// persisting reusable per-package facts via GOCACHEPROG or local GOCACHE.
func BuildPlan(opts PlanOptions) (*TestPlan, error) {
	store, err := factcache.Open()
	if err != nil {
		return nil, err
	}
	defer store.Close()

	pl := &selector.Planner{
		Cache:      store,
		BuildFlags: opts.BuildFlags,
	}
	return pl.BuildPlan(opts.BaseDir, opts.HeadDir, opts.BaseRev, opts.HeadRev)
}

// RenderGoTestCLI formats a TestPlan as newline-delimited or coalesced `go test` arguments.
func RenderGoTestCLI(plan *TestPlan, coalesce bool) string {
	return selector.RenderGoTestCLI(plan, coalesce)
}

// ExplainLine analyses what tests establish about relFile:line inside repoRoot,
// combining backward slicing, `-overlay` short-circuit/relational probes,
// micro-mutation, and Go 1.27 `goroutineleak` detection.
func ExplainLine(repoRoot, relFile string, line int, explicitReachingTests []string) (*ExplainReport, error) {
	return explain.AnalyzeTarget(repoRoot, relFile, line, explicitReachingTests)
}

// EvaluateShadowRun compares a `gotia` TestPlan against baseline and shadow `go test -json` streams.
func EvaluateShadowRun(
	plan *TestPlan,
	baselineJSON, shadowJSON []byte,
	baselineTimeTxt, analysisTimeTxt, execTimeTxt string,
) (*ShadowAuditReport, error) {
	return audit.EvaluateShadowRun(plan, baselineJSON, shadowJSON, baselineTimeTxt, analysisTimeTxt, execTimeTxt)
}

// RenderShadowMarkdown formats a ShadowAuditReport as a GitHub Actions Markdown summary.
func RenderShadowMarkdown(rep *ShadowAuditReport) string {
	return audit.RenderMarkdownSummary(rep)
}
