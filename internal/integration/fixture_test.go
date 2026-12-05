//go:build go1.27

package integration_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ivanvanderbyl/gotia"
	"github.com/ivanvanderbyl/gotia/internal/explain"
	"github.com/ivanvanderbyl/gotia/internal/factcache"
	"github.com/ivanvanderbyl/gotia/internal/selector"
)

type fixtureEnv struct {
	baseDir  string
	headDir  string
	cacheDir string
}

func setupFixtureTrees(t *testing.T) *fixtureEnv {
	t.Helper()
	root := t.TempDir()
	env := &fixtureEnv{
		baseDir:  filepath.Join(root, "base"),
		headDir:  filepath.Join(root, "head"),
		cacheDir: filepath.Join(root, "gocache"),
	}
	t.Setenv("GOCACHE", env.cacheDir)
	t.Setenv("GOCACHEPROG", "")

	writeFiles(t, filepath.Join(root, "extmod-v1"), map[string]string{
		"go.mod": "module example.com/extmod\n\ngo 1.27\n",
		"ext.go": "package extmod\n\nfunc Tag() string { return \"v1\" }\n",
	})
	writeFiles(t, filepath.Join(root, "extmod-v2"), map[string]string{
		"go.mod": "module example.com/extmod\n\ngo 1.27\n",
		"ext.go": "package extmod\n\nfunc Tag() string { return \"v2\" }\n",
	})

	commonFiles := map[string]string{
		"go.mod": `module fixture

go 1.27

require example.com/extmod v1.0.0

replace example.com/extmod => ../extmod-v1
`,
		"fee/fee.go": `package fee

func ComputeFee(amount, limit int, vip bool) int {
	if vip && amount > 0 {
		amount -= 1
	}
	if amount <= limit {
		return 10
	}
	return 25
}

func DispatchAsync(cancelEarly bool) int {
	ch := make(chan int)
	go func() {
		ch <- 42
	}()
	if cancelEarly {
		return -1
	}
	return <-ch
}
`,
		"testutil/helper.go": `package testutil

import "example.com/extmod"

func Banner() string { return extmod.Tag() }
`,
		"checkout/preview.go": `package checkout

import "fixture/fee"

type FeeFunc func(amount, limit int, vip bool) int

func noopFee(amount, limit int, vip bool) int { return 0 }

func PreviewDirect(amount, limit int) int {
	return fee.ComputeFee(amount, limit, false)
}

func PreviewWithReassignedCallback(amount, limit int) int {
	fn := FeeFunc(noopFee)
	fn = fee.ComputeFee
	return fn(amount, limit, false)
}
`,
		"checkout/preview_test.go": `package checkout_test

import (
	"fixture/checkout"
	"fixture/testutil"
	"testing"
)

func TestDirect(t *testing.T) {
	_ = testutil.Banner()
	if got := checkout.PreviewDirect(50, 100); got != 10 {
		t.Fatalf("under limit: got %d, want 10", got)
	}
	if got := checkout.PreviewDirect(150, 100); got != 25 {
		t.Fatalf("over limit: got %d, want 25", got)
	}
}

func TestCallback(t *testing.T) {
	if got := checkout.PreviewWithReassignedCallback(40, 100); got != 10 {
		t.Fatalf("callback: got %d, want 10", got)
	}
}

func TestUnrelatedHelper(t *testing.T) {
	if 1+1 != 2 {
		t.Fatal("math broke")
	}
}
`,
		"independent/health.go": `package independent

func Status() string { return "ok" }
`,
		"independent/health_test.go": `package independent

import "testing"

func TestHealth(t *testing.T) {
	if Status() != "ok" {
		t.Fatal("bad status")
	}
}
`,
	}

	writeFiles(t, env.baseDir, commonFiles)
	writeFiles(t, env.headDir, commonFiles)
	return env
}

func TestPlan_DirectAndReassignedCallback_ColdWarmIncremental(t *testing.T) {
	env := setupFixtureTrees(t)

	writeFile(t, filepath.Join(env.headDir, "fee/fee.go"), `package fee

func ComputeFee(amount, limit int, vip bool) int {
	if vip && amount > 0 {
		amount -= 1
	}
	if amount <= limit {
		return 10
	}
	return 30
}

func DispatchAsync(cancelEarly bool) int {
	ch := make(chan int)
	go func() { ch <- 42 }()
	if cancelEarly {
		return -1
	}
	return <-ch
}
`)
	store, err := factcache.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	planner := &selector.Planner{Cache: store}

	coldPlan, err := planner.BuildPlan(env.baseDir, env.headDir, "base", "head")
	if err != nil {
		t.Fatalf("cold BuildPlan: %v", err)
	}
	if coldPlan.Stats.CacheMisses == 0 {
		t.Fatalf("expected cold cache misses, got stats=%+v", coldPlan.Stats)
	}

	decisions := indexDecisions(coldPlan.Decisions)
	if decisions["fixture/checkout::TestDirect"] != gotia.RunTest {
		t.Errorf("TestDirect decision = %q, want RUN_TEST", decisions["fixture/checkout::TestDirect"])
	}
	if decisions["fixture/checkout::TestCallback"] != gotia.RunTest {
		t.Errorf("TestCallback decision = %q, want RUN_TEST (finding TestDirect must not hide callback)", decisions["fixture/checkout::TestCallback"])
	}
	if decisions["fixture/checkout::TestUnrelatedHelper"] != gotia.SkipUnreachable {
		t.Errorf("TestUnrelatedHelper decision = %q, want SKIP_UNREACHABLE", decisions["fixture/checkout::TestUnrelatedHelper"])
	}
	if decisions["fixture/independent::package"] != gotia.SkipOutsideCone {
		t.Errorf("fixture/independent decision = %q, want SKIP_OUTSIDE_CONE", decisions["fixture/independent::package"])
	}

	cliLine := strings.TrimSpace(gotia.RenderGoTestCLI(coldPlan, false))
	wantCLI := "-run ^(TestCallback|TestDirect)$ fixture/checkout"
	if cliLine != wantCLI {
		t.Fatalf("RenderGoTestCLI = %q, want %q", cliLine, wantCLI)
	}

	goTestArgs := append([]string{"test", "-v"}, strings.Fields(cliLine)...)
	cmd := exec.Command("go", goTestArgs...)
	cmd.Dir = env.baseDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("piped go test failed: %v\n%s", err, string(out))
	}
	if !bytes.Contains(out, []byte("=== RUN   TestDirect")) || !bytes.Contains(out, []byte("=== RUN   TestCallback")) {
		t.Errorf("go test output missing expected tests:\n%s", string(out))
	}
	if bytes.Contains(out, []byte("TestUnrelatedHelper")) {
		t.Errorf("go test unexpectedly ran TestUnrelatedHelper:\n%s", string(out))
	}

	// Warm comment-only diff check
	writeFile(t, filepath.Join(env.headDir, "fee/fee.go"), `package fee

// Cosmetic comment that must not invalidate normalized AST hash.
func ComputeFee(amount, limit int, vip bool) int {

	if vip && amount > 0 {
		amount -= 1
	}
	if amount <= limit {
		return 10
	}
	return 25
}

func DispatchAsync(cancelEarly bool) int {
	ch := make(chan int)
	go func() { ch <- 42 }()
	if cancelEarly {
		return -1
	}
	return <-ch
}
`)
	hitsBefore := store.Hits.Load()
	warmPlan, err := planner.BuildPlan(env.baseDir, env.headDir, "base", "head-comments")
	if err != nil {
		t.Fatalf("warm BuildPlan: %v", err)
	}
	if store.Hits.Load() <= hitsBefore {
		t.Errorf("expected warm cache hits on unchanged packages")
	}
	if warmPlan.Stats.SelectedPackages != 0 {
		t.Errorf("comment-only diff selected %d packages, want 0", warmPlan.Stats.SelectedPackages)
	}

	// Incremental single-package change
	writeFile(t, filepath.Join(env.headDir, "independent/health.go"), `package independent

func Status() string { return "degraded" }
`)
	hitsBeforeInc := store.Hits.Load()
	incPlan, err := planner.BuildPlan(env.baseDir, env.headDir, "base", "head-inc")
	if err != nil {
		t.Fatalf("incremental BuildPlan: %v", err)
	}
	if store.Hits.Load() <= hitsBeforeInc {
		t.Errorf("expected cache hits on untouched packages")
	}
	incDec := indexDecisions(incPlan.Decisions)
	if incDec["fixture/independent::TestHealth"] != gotia.RunTest {
		t.Errorf("expected TestHealth RUN_TEST, got %q", incDec["fixture/independent::TestHealth"])
	}
	if incDec["fixture/checkout::package"] != gotia.SkipOutsideCone {
		t.Errorf("expected fixture/checkout SKIP_OUTSIDE_CONE, got %q", incDec["fixture/checkout::package"])
	}
}

func TestPlan_ExternalModuleUpgradeViaTransitiveExternalTestHelper(t *testing.T) {
	env := setupFixtureTrees(t)

	writeFile(t, filepath.Join(env.headDir, "go.mod"), `module fixture

go 1.27

require example.com/extmod v1.1.0

replace example.com/extmod => ../extmod-v2
`)
	plan, err := gotia.BuildPlan(gotia.PlanOptions{
		BaseDir: env.baseDir,
		HeadDir: env.headDir,
		BaseRev: "base",
		HeadRev: "head-mod-upgrade",
	})
	if err != nil {
		t.Fatalf("module upgrade BuildPlan: %v", err)
	}
	if len(plan.UpgradedModules) != 1 {
		t.Fatalf("UpgradedModules = %v, want 1 upgraded module", plan.UpgradedModules)
	}
	dec := indexDecisions(plan.Decisions)
	if dec["fixture/checkout::package"] != gotia.RunPackage {
		t.Errorf("fixture/checkout decision = %q, want RUN_PACKAGE", dec["fixture/checkout::package"])
	}
	if dec["fixture/independent::package"] != gotia.SkipOutsideCone {
		t.Errorf("fixture/independent decision = %q, want SKIP_OUTSIDE_CONE", dec["fixture/independent::package"])
	}
}

func TestPlan_Go127GenericMethodAndSelectorStructLiteral(t *testing.T) {
	env := setupFixtureTrees(t)

	baseCalc := `package fee

type Limits struct {
	Cap int
}

type Policy struct {
	Limits
}

type Calculator struct{}

func (c *Calculator) Scale[N ~int | ~int64](v N, pol Policy) N {
	if int(v) > pol.Cap {
		return N(pol.Cap)
	}
	return v
}
`
	callerCode := `package checkout

import "fixture/fee"

func ApplyDirectGenericMethod(x int) int {
	var c fee.Calculator
	pol := fee.Policy{Limits.Cap: 100}
	return c.Scale(x, pol)
}

func ApplyInferredGenericMethodCallback(x int) int {
	var c fee.Calculator
	var fn func(int, fee.Policy) int = c.Scale
	return fn(x, fee.Policy{Limits.Cap: 50})
}
`
	callerTest := `package checkout_test

import (
	"fixture/checkout"
	"testing"
)

func TestGenericMethodDirect(t *testing.T) {
	if got := checkout.ApplyDirectGenericMethod(120); got != 100 {
		t.Fatalf("got %d, want 100", got)
	}
}

func TestGenericMethodInferredCallback(t *testing.T) {
	if got := checkout.ApplyInferredGenericMethodCallback(80); got != 50 {
		t.Fatalf("got %d, want 50", got)
	}
}
`
	writeFile(t, filepath.Join(env.baseDir, "fee/calc.go"), baseCalc)
	writeFile(t, filepath.Join(env.baseDir, "checkout/calc_call.go"), callerCode)
	writeFile(t, filepath.Join(env.baseDir, "checkout/calc_call_test.go"), callerTest)

	headCalc := string(bytes.Replace([]byte(baseCalc), []byte("return N(pol.Cap)"), []byte("return N(pol.Cap - 1)"), 1))
	writeFile(t, filepath.Join(env.headDir, "fee/calc.go"), headCalc)
	writeFile(t, filepath.Join(env.headDir, "checkout/calc_call.go"), callerCode)
	writeFile(t, filepath.Join(env.headDir, "checkout/calc_call_test.go"), callerTest)

	plan, err := gotia.BuildPlan(gotia.PlanOptions{
		BaseDir: env.baseDir,
		HeadDir: env.headDir,
		BaseRev: "base",
		HeadRev: "head-go127-generic-method",
	})
	if err != nil {
		t.Fatalf("BuildPlan failed on Go 1.27 generic method + selector literal: %v", err)
	}

	dec := indexDecisions(plan.Decisions)
	if dec["fixture/checkout::TestGenericMethodDirect"] != gotia.RunTest {
		t.Errorf("TestGenericMethodDirect = %q, want RUN_TEST", dec["fixture/checkout::TestGenericMethodDirect"])
	}
	if dec["fixture/checkout::TestGenericMethodInferredCallback"] != gotia.RunTest {
		t.Errorf("TestGenericMethodInferredCallback = %q, want RUN_TEST", dec["fixture/checkout::TestGenericMethodInferredCallback"])
	}
	if dec["fixture/checkout::TestUnrelatedHelper"] != gotia.SkipUnreachable {
		t.Errorf("TestUnrelatedHelper = %q, want SKIP_UNREACHABLE", dec["fixture/checkout::TestUnrelatedHelper"])
	}
	if dec["fixture/independent::package"] != gotia.SkipOutsideCone {
		t.Errorf("fixture/independent = %q, want SKIP_OUTSIDE_CONE", dec["fixture/independent::package"])
	}
}

func TestExplain_ShortCircuit_BoundarySurvival_Leak_And_EqualityKill(t *testing.T) {
	env := setupFixtureTrees(t)

	writeFile(t, filepath.Join(env.headDir, "fee/fee_test.go"), `package fee

import "testing"

func TestFeeSidesWithoutEquality(t *testing.T) {
	if got := ComputeFee(50, 100, false); got != 10 {
		t.Fatalf("got %d, want 10", got)
	}
	if got := ComputeFee(150, 100, false); got != 25 {
		t.Fatalf("got %d, want 25", got)
	}
}

func TestDispatchAsyncNormal(t *testing.T) {
	if got := DispatchAsync(false); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}
`)
	targetAbs := filepath.Join(env.headDir, "fee/fee.go")
	origSrc, err := os.ReadFile(targetAbs)
	if err != nil {
		t.Fatal(err)
	}

	probeSC, err := explain.RunOverlayProbe(
		env.headDir, targetAbs, origSrc, 4, "fixture/fee", "fee", []string{"TestFeeSidesWithoutEquality"},
	)
	if err != nil {
		t.Fatalf("RunOverlayProbe line 4: %v", err)
	}
	if probeSC.Observations["sc_rhs_skipped"] == 0 || probeSC.Observations["sc_rhs_eval"] != 0 {
		t.Errorf("expected short-circuited RHS skipped>0 and eval==0, got %+v", probeSC.Observations)
	}

	probeRel, err := explain.RunOverlayProbe(
		env.headDir, targetAbs, origSrc, 7, "fixture/fee", "fee", []string{"TestFeeSidesWithoutEquality"},
	)
	if err != nil {
		t.Fatalf("RunOverlayProbe line 7: %v", err)
	}
	if probeRel.Observations["rel_lt"] != 1 || probeRel.Observations["rel_gt"] != 1 || probeRel.Observations["rel_eq"] != 0 {
		t.Errorf("unexpected relational observations: %+v", probeRel.Observations)
	}

	mutants := explain.GenerateLineMutants(targetAbs, origSrc, 7)
	var leqToLt *explain.MutantSpec
	for i := range mutants {
		if strings.Contains(mutants[i].Desc, "<= to <") {
			leqToLt = &mutants[i]
		}
	}
	if leqToLt == nil {
		t.Fatal("missing `changing <= to <` mutant")
	}

	surviveOutcome := explain.RunOverlayMutant(
		env.headDir, targetAbs, *leqToLt, "fixture/fee", "fee",
		[]string{"TestFeeSidesWithoutEquality"}, probeRel.BaselineLeaks, probeRel.Elapsed,
	)
	if surviveOutcome.Killed || surviveOutcome.Status != "SURVIVED" {
		t.Errorf("expected `<= to <` mutant to SURVIVE without equality test, got %+v", surviveOutcome)
	}

	writeFile(t, filepath.Join(env.headDir, "fee/fee_test.go"), `package fee

import "testing"

func TestFeeSidesWithEquality(t *testing.T) {
	if got := ComputeFee(50, 100, false); got != 10 {
		t.Fatalf("under: got %d, want 10", got)
	}
	if got := ComputeFee(100, 100, false); got != 10 {
		t.Fatalf("at equality limit: got %d, want 10", got)
	}
	if got := ComputeFee(150, 100, false); got != 25 {
		t.Fatalf("over: got %d, want 25", got)
	}
}
`)
	killedOutcome := explain.RunOverlayMutant(
		env.headDir, targetAbs, *leqToLt, "fixture/fee", "fee",
		[]string{"TestFeeSidesWithEquality"}, probeRel.BaselineLeaks, probeRel.Elapsed,
	)
	if !killedOutcome.Killed || killedOutcome.Status != "KILLED_BY_ASSERTION" {
		t.Fatalf("expected `<= to <` mutant KILLED_BY_ASSERTION, got %+v", killedOutcome)
	}

	// Unconditional Go 1.27 goroutineleak check
	writeFile(t, filepath.Join(env.headDir, "fee/leak_weak_test.go"), `package fee

import "testing"

func TestDispatchWeakNoAssert(t *testing.T) {
	_ = DispatchAsync(false)
}
`)
	leakMutSrc := bytes.Replace(origSrc, []byte("if cancelEarly {"), []byte("if !cancelEarly {"), 1)
	leakOutcome := explain.RunOverlayMutant(
		env.headDir, targetAbs,
		explain.MutantSpec{Desc: "flip cancelEarly guard", MutatedSrc: leakMutSrc},
		"fixture/fee", "fee",
		[]string{"TestDispatchWeakNoAssert"}, 0, probeRel.Elapsed,
	)
	if !leakOutcome.Killed || leakOutcome.Status != "KILLED_BY_GOROUTINE_LEAK" {
		t.Fatalf("expected Go 1.27 goroutineleak to kill stranded sender mutant, got %+v", leakOutcome)
	}
}

func TestShadowAudit_DetectsOmittedAssertionAndBuildFailures(t *testing.T) {
	plan := &gotia.TestPlan{
		BaseRev: "aaa11111",
		HeadRev: "bbb22222",
		Executions: []gotia.PackageExecution{
			{Package: "alcova/pkg/billing", WholePkg: false, RunRegex: "^TestBillingSuite$/^TestInvoice$"},
		},
		Decisions: []gotia.CandidateDecision{
			{Package: "alcova/pkg/billing", Variant: "internal_test", TestFunc: "TestBillingSuite", SuiteMethod: "TestInvoice", Decision: gotia.RunSuiteMethod},
			{Package: "alcova/pkg/billing", Variant: "internal_test", TestFunc: "TestBillingSuite", SuiteMethod: "TestRefund", Decision: gotia.SkipUnreachable},
			{Package: "alcova/pkg/auth", Variant: "package", Decision: gotia.SkipOutsideCone},
		},
		Stats: gotia.PlanStats{TotalPackages: 10, SelectedPackages: 1, SelectedTests: 1},
	}

	baselineNDJSON := strings.Join([]string{
		`{"Action":"run","Package":"alcova/pkg/billing","Test":"TestBillingSuite"}`,
		`{"Action":"run","Package":"alcova/pkg/billing","Test":"TestBillingSuite/TestRefund"}`,
		`{"Action":"output","Package":"alcova/pkg/billing","Test":"TestBillingSuite/TestRefund","OutputType":"frame","Output":"=== RUN   TestBillingSuite/TestRefund\n"}`,
		`{"Action":"output","Package":"alcova/pkg/billing","Test":"TestBillingSuite/TestRefund","OutputType":"error","Output":"    refund_test.go:91: Error Trace:\n"}`,
		`{"Action":"output","Package":"alcova/pkg/billing","Test":"TestBillingSuite/TestRefund","OutputType":"error-continue","Output":"        Expected: 500, Actual: 0\n"}`,
		`{"Action":"fail","Package":"alcova/pkg/billing","Test":"TestBillingSuite/TestRefund","Elapsed":0.04}`,
		`{"Action":"fail","Package":"alcova/pkg/auth","FailedBuild":"alcova/pkg/auth [alcova/pkg/auth.test]","Elapsed":0.12}`,
	}, "\n") + "\n"

	baseTime := "Elapsed (wall clock) time (h:mm:ss or m:ss): 0:42.50\nMaximum resident set size (kbytes): 912000\n"
	analTime := "Elapsed (wall clock) time (h:mm:ss or m:ss): 0:02.10\nMaximum resident set size (kbytes): 245000\n"
	execTime := "Elapsed (wall clock) time (h:mm:ss or m:ss): 0:06.40\nMaximum resident set size (kbytes): 310000\n"

	rep, err := gotia.EvaluateShadowRun(plan, []byte(baselineNDJSON), nil, baseTime, analTime, execTime)
	if err != nil {
		t.Fatalf("EvaluateShadowRun: %v", err)
	}
	if len(rep.OmittedFailures) != 2 {
		t.Fatalf("OmittedFailures = %+v, want 2", rep.OmittedFailures)
	}
	if rep.OmittedFailures[0].Kind != "BUILD_FAILURE" || rep.OmittedFailures[0].Package != "alcova/pkg/auth" {
		t.Errorf("unexpected first omitted failure: %+v", rep.OmittedFailures[0])
	}
	if rep.OmittedFailures[1].Location != "refund_test.go:91" || rep.OmittedFailures[1].Decision != string(gotia.SkipUnreachable) {
		t.Errorf("expected OutputType location refund_test.go:91 and SKIP_UNREACHABLE, got %+v", rep.OmittedFailures[1])
	}
}

func indexDecisions(ds []gotia.CandidateDecision) map[string]gotia.DecisionKind {
	m := make(map[string]gotia.DecisionKind, len(ds))
	for _, d := range ds {
		if d.Variant == "package" {
			m[d.Package+"::package"] = d.Decision
		} else if d.SuiteMethod != "" {
			m[d.Package+"::"+d.TestFunc+"/"+d.SuiteMethod] = d.Decision
		} else {
			m[d.Package+"::"+d.TestFunc] = d.Decision
		}
	}
	return m
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		writeFile(t, filepath.Join(root, rel), body)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
