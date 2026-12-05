//go:build go1.27

package model

type DecisionKind string

const (
	RunTest         DecisionKind = "RUN_TEST"
	RunSuiteMethod  DecisionKind = "RUN_SUITE_METHOD"
	RunSuiteAll     DecisionKind = "RUN_SUITE_ALL"
	RunPackage      DecisionKind = "RUN_PACKAGE"
	SkipUnreachable DecisionKind = "SKIP_UNREACHABLE"
	SkipOutsideCone DecisionKind = "SKIP_OUTSIDE_CONE"
)

type FallbackReason string

const (
	FallbackNone                 FallbackReason = ""
	FallbackExternalModUpgrade   FallbackReason = "EXTERNAL_MOD_UPGRADE"
	FallbackInitOrGlobalChanged  FallbackReason = "INIT_OR_PACKAGE_VAR_CHANGED"
	FallbackBuildOrEmbedChanged  FallbackReason = "BUILD_TAG_OR_EMBED_CHANGED"
	FallbackSuiteLifecycleChange FallbackReason = "SUITE_LIFECYCLE_OR_STRUCT_CHANGED"
	FallbackDynamicUncertainty   FallbackReason = "DYNAMIC_REFLECT_UNSAFE_CGO"
	FallbackScanIncomplete       FallbackReason = "SCAN_OR_TYPECHECK_INCOMPLETE"
	FallbackDeletedOrNonGoFile   FallbackReason = "NON_GO_OR_DELETED_PACKAGE_FILE"
)

type CandidateDecision struct {
	Package     string         `json:"package"`
	Variant     string         `json:"variant"`
	TestFunc    string         `json:"test_func,omitzero"`
	SuiteMethod string         `json:"suite_method,omitzero"`
	RunPattern  string         `json:"run_pattern,omitzero"`
	Decision    DecisionKind   `json:"decision"`
	Fallback    FallbackReason `json:"fallback_reason,omitzero"`
	Witness     []string       `json:"witness,omitzero"`
}

type PackageExecution struct {
	Package    string   `json:"package"`
	WholePkg   bool     `json:"whole_package"`
	RunRegex   string   `json:"run_regex,omitzero"`
	GoTestArgs []string `json:"go_test_args"`
	Reason     string   `json:"reason"`
}

type TestPlan struct {
	BaseRev         string              `json:"base_rev"`
	HeadRev         string              `json:"head_rev"`
	UpgradedModules []string            `json:"upgraded_modules,omitzero"`
	Executions      []PackageExecution  `json:"executions"`
	Decisions       []CandidateDecision `json:"decisions"`
	Stats           PlanStats           `json:"stats"`
}

type PlanStats struct {
	TotalPackages         int    `json:"total_packages"`
	ConePackages          int    `json:"cone_packages"`
	SelectedPackages      int    `json:"selected_packages"`
	SelectedTests         int    `json:"selected_tests"`
	WholePackageFallbacks int    `json:"whole_package_fallbacks"`
	CacheHits             int    `json:"cache_hits"`
	CacheMisses           int    `json:"cache_misses"`
	CacheBackend          string `json:"cache_backend"`
	AnalysisMillis        int64  `json:"analysis_ms"`
	PeakAllocBytes        uint64 `json:"peak_alloc_bytes"`
}

type ExplainVerdict string

const (
	VerdictUnreachableStatic ExplainVerdict = "UNREACHABLE_STATICALLY"
	VerdictReachableUnobs    ExplainVerdict = "REACHABLE_UNOBSERVED"
	VerdictObservedWeak      ExplainVerdict = "OBSERVED_WEAK_ASSERTION"
	VerdictVerifiedStrong    ExplainVerdict = "VERIFIED_BY_ASSERTION"
	VerdictUnsupported       ExplainVerdict = "UNSUPPORTED_OR_UNKNOWN"
)

type ExplainReport struct {
	File              string            `json:"file"`
	Line              int               `json:"line"`
	Package           string            `json:"package"`
	Function          string            `json:"function,omitzero"`
	TargetExpr        string            `json:"target_expr,omitzero"`
	InfluencingInputs []string          `json:"influencing_inputs,omitzero"`
	ReachingTests     []string          `json:"reaching_tests,omitzero"`
	Observations      map[string]int    `json:"runtime_observations,omitzero"`
	Mutations         []MutationOutcome `json:"mutations,omitzero"`
	Verdict           ExplainVerdict    `json:"verdict"`
	Finding           string            `json:"finding"`
}

type MutationOutcome struct {
	Description string   `json:"description"`
	Killed      bool     `json:"killed"`
	KilledBy    []string `json:"killed_by,omitzero"`
	Status      string   `json:"status"`
}
