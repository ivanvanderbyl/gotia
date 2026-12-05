//go:build go1.27

package audit

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ivanvanderbyl/gotia/internal/model"
	"github.com/ivanvanderbyl/gotia/internal/testjson"
)

type OmittedFailure struct {
	Kind      string `json:"kind"`
	Package   string `json:"package"`
	Test      string `json:"test,omitzero"`
	Decision  string `json:"gotia_decision"`
	Location  string `json:"location,omitzero"`
	ErrorHead string `json:"error_head,omitzero"`
}

type ResourceTiming struct {
	WallSeconds float64 `json:"wall_seconds"`
	MaxRSSKB    int64   `json:"max_rss_kb"`
}

type ShadowAuditReport struct {
	BaseRev               string                       `json:"base_rev"`
	HeadRev               string                       `json:"head_rev"`
	SelectedPackages      int                          `json:"selected_packages"`
	TotalPackages         int                          `json:"total_packages"`
	SelectedTests         int                          `json:"selected_tests"`
	FallbackCounts        map[model.FallbackReason]int `json:"fallback_counts,omitzero"`
	BaselineFailedTests   int                          `json:"baseline_failed_tests"`
	BaselineFailedBuilds  int                          `json:"baseline_failed_builds"`
	OmittedFailures       []OmittedFailure             `json:"omitted_failures,omitzero"`
	BaselineTiming        ResourceTiming               `json:"baseline_timing"`
	AnalysisTiming        ResourceTiming               `json:"analysis_timing"`
	ShadowExecTiming      ResourceTiming               `json:"shadow_exec_timing"`
	EndToEndShadowSeconds float64                      `json:"end_to_end_shadow_seconds"`
	NetWallSavedSeconds   float64                      `json:"net_wall_saved_seconds"`
}

func EvaluateShadowRun(
	plan *model.TestPlan,
	baselineJSON, shadowJSON []byte,
	baselineTimeTxt, analysisTimeTxt, execTimeTxt string,
) (*ShadowAuditReport, error) {
	baseSum, err := testjson.ParseBytes(baselineJSON)
	if err != nil {
		return nil, fmt.Errorf("parse baseline test2json: %w", err)
	}
	if len(shadowJSON) > 0 {
		_, _ = testjson.ParseBytes(shadowJSON)
	}

	rep := &ShadowAuditReport{
		BaseRev:              plan.BaseRev,
		HeadRev:              plan.HeadRev,
		SelectedPackages:     plan.Stats.SelectedPackages,
		TotalPackages:        plan.Stats.TotalPackages,
		SelectedTests:        plan.Stats.SelectedTests,
		FallbackCounts:       make(map[model.FallbackReason]int),
		BaselineFailedTests:  len(baseSum.FailedTests),
		BaselineFailedBuilds: len(baseSum.FailedPackages),
		BaselineTiming:       parseGNUTime(baselineTimeTxt),
		AnalysisTiming:       parseGNUTime(analysisTimeTxt),
		ShadowExecTiming:     parseGNUTime(execTimeTxt),
	}
	rep.EndToEndShadowSeconds = rep.AnalysisTiming.WallSeconds + rep.ShadowExecTiming.WallSeconds
	rep.NetWallSavedSeconds = rep.BaselineTiming.WallSeconds - rep.EndToEndShadowSeconds

	wholePkgSelected := make(map[string]bool)
	testDecision := make(map[string]model.DecisionKind)
	pkgDecision := make(map[string]model.DecisionKind)

	for _, d := range plan.Decisions {
		if d.Fallback != model.FallbackNone {
			rep.FallbackCounts[d.Fallback]++
		}
		if d.Variant == "package" {
			pkgDecision[d.Package] = d.Decision
			if d.Decision == model.RunPackage {
				wholePkgSelected[d.Package] = true
			}
			continue
		}
		if d.SuiteMethod != "" {
			testDecision[d.Package+"::"+d.TestFunc+"/"+d.SuiteMethod] = d.Decision
		} else if d.TestFunc != "" {
			testDecision[d.Package+"::"+d.TestFunc] = d.Decision
		}
	}

	for pkg, failedBuildID := range baseSum.FailedPackages {
		if failedBuildID == "package_level_fail_or_panic" {
			continue
		}
		if !isPackageCoveredByPlan(pkg, plan) {
			rep.OmittedFailures = append(rep.OmittedFailures, OmittedFailure{
				Kind:      "BUILD_FAILURE",
				Package:   pkg,
				Decision:  string(lookupPkgDecision(pkg, pkgDecision)),
				ErrorHead: "FailedBuild: " + failedBuildID,
			})
		}
	}

	for key, site := range baseSum.FailedTests {
		pkg, testName, _ := strings.Cut(key, "::")
		covered, dec := isTestCovered(pkg, testName, wholePkgSelected, testDecision, pkgDecision)
		if !covered {
			kind := "TEST_ASSERTION"
			if site.Fallback {
				kind = "PANIC_OR_RAW_FAIL"
			}
			head := ""
			if len(site.Messages) > 0 {
				head, _, _ = strings.Cut(site.Messages[0], "\n")
				if head == "" {
					head = site.Messages[0]
				}
			}
			rep.OmittedFailures = append(rep.OmittedFailures, OmittedFailure{
				Kind:      kind,
				Package:   pkg,
				Test:      testName,
				Decision:  string(dec),
				Location:  site.Location,
				ErrorHead: head,
			})
		}
	}

	slices.SortFunc(rep.OmittedFailures, func(a, b OmittedFailure) int {
		return strings.Compare(a.Package+"::"+a.Test, b.Package+"::"+b.Test)
	})
	return rep, nil
}

func isTestCovered(
	pkg, fullTestName string,
	wholePkg map[string]bool,
	testDec map[string]model.DecisionKind,
	pkgDec map[string]model.DecisionKind,
) (bool, model.DecisionKind) {
	if wholePkg[pkg] {
		return true, model.RunPackage
	}
	parts := strings.Split(fullTestName, "/")
	for i := len(parts); i >= 1; i-- {
		prefix := pkg + "::" + strings.Join(parts[:i], "/")
		if d, ok := testDec[prefix]; ok {
			switch d {
			case model.RunTest, model.RunSuiteAll, model.RunSuiteMethod, model.RunPackage:
				return true, d
			default:
				return false, d
			}
		}
	}
	if d, ok := pkgDec[pkg]; ok {
		return false, d
	}
	return false, "UNLISTED_CANDIDATE"
}

func isPackageCoveredByPlan(pkg string, plan *model.TestPlan) bool {
	for _, ex := range plan.Executions {
		if ex.Package == pkg {
			return true
		}
	}
	return false
}

func lookupPkgDecision(pkg string, pkgDec map[string]model.DecisionKind) model.DecisionKind {
	if d, ok := pkgDec[pkg]; ok {
		return d
	}
	return "UNLISTED_PACKAGE"
}

var (
	rssRe  = regexp.MustCompile(`Maximum resident set size \(kbytes\):\s*(\d+)`)
	wallRe = regexp.MustCompile(`Elapsed \(wall clock\) time \(h:mm:ss or m:ss\):\s*([0-9:.]+)`)
)

func parseGNUTime(txt string) ResourceTiming {
	var rt ResourceTiming
	if m := rssRe.FindStringSubmatch(txt); len(m) == 2 {
		rt.MaxRSSKB, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := wallRe.FindStringSubmatch(txt); len(m) == 2 {
		rt.WallSeconds = parseColonDuration(m[1])
	}
	return rt
}

func parseColonDuration(s string) float64 {
	var total float64
	for p := range strings.SplitSeq(s, ":") {
		v, _ := strconv.ParseFloat(p, 64)
		total = total*60 + v
	}
	return total
}

func RenderMarkdownSummary(r *ShadowAuditReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### `gotia` Go 1.27 Shadow Replay (`%s` .. `%s`)\n\n", shortSHA(r.BaseRev), shortSHA(r.HeadRev))
	fmt.Fprintf(&b, "| Metric | Baseline CI | `gotia` Analysis | `gotia` Selected `go test` | `gotia` End-to-End |\n")
	fmt.Fprintf(&b, "| :--- | ---: | ---: | ---: | ---: |\n")
	fmt.Fprintf(&b, "| **Wall Time** | %.2fs | %.2fs | %.2fs | **%.2fs** (net %+.2fs) |\n",
		r.BaselineTiming.WallSeconds,
		r.AnalysisTiming.WallSeconds,
		r.ShadowExecTiming.WallSeconds,
		r.EndToEndShadowSeconds,
		-r.NetWallSavedSeconds,
	)
	fmt.Fprintf(&b, "| **Peak RSS** | %.1f MB | %.1f MB | %.1f MB | — |\n\n",
		float64(r.BaselineTiming.MaxRSSKB)/1024.0,
		float64(r.AnalysisTiming.MaxRSSKB)/1024.0,
		float64(r.ShadowExecTiming.MaxRSSKB)/1024.0,
	)
	fmt.Fprintf(&b, "- **Selection:** %d / %d test-bearing packages (%d individual test/suite targets)\n",
		r.SelectedPackages, r.TotalPackages, r.SelectedTests)
	fmt.Fprintf(&b, "- **Omitted Baseline Failures:** **%d** (out of %d failed tests, %d failed builds)\n",
		len(r.OmittedFailures), r.BaselineFailedTests, r.BaselineFailedBuilds)

	if len(r.FallbackCounts) > 0 {
		fmt.Fprintf(&b, "- **Whole-Package/Suite Fallbacks:** ")
		var fbParts []string
		for k, v := range r.FallbackCounts {
			fbParts = append(fbParts, fmt.Sprintf("`%s`: %d", k, v))
		}
		slices.Sort(fbParts)
		fmt.Fprintf(&b, "%s\n", strings.Join(fbParts, ", "))
	}

	if len(r.OmittedFailures) > 0 {
		fmt.Fprintf(&b, "\n#### Omitted Failures (Action Required Before Gating)\n")
		fmt.Fprintf(&b, "| Kind | Package | Test | `gotia` Decision | Assertion Location | Error |\n")
		fmt.Fprintf(&b, "| :--- | :--- | :--- | :--- | :--- | :--- |\n")
		for _, om := range r.OmittedFailures {
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | `%s` | %s |\n",
				om.Kind, om.Package, om.Test, om.Decision, om.Location, om.ErrorHead)
		}
	}
	return b.String()
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return os.ExpandEnv(s)
}
