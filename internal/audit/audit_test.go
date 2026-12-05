//go:build go1.27

package audit_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/ivanvanderbyl/gotia/internal/audit"
	"github.com/ivanvanderbyl/gotia/internal/plan"
)

func TestOmittedFailures(t *testing.T) {
	// A full run in which eight things fail.
	events := strings.Join([]string{
		`{"Action":"pass","Package":"m/a","Test":"TestFine"}`,
		`{"Action":"fail","Package":"m/a","Test":"TestSelected"}`,
		`{"Action":"fail","Package":"m/a","Test":"TestLeftOut"}`,
		`{"Action":"fail","Package":"m/a"}`,
		`{"Action":"fail","Package":"m/suite","Test":"TestSuite/TestSelectedMethod"}`,
		`{"Action":"fail","Package":"m/suite","Test":"TestSuite/TestOtherMethod"}`,
		`{"Action":"fail","Package":"m/suite","Test":"TestSuite"}`,
		`{"Action":"fail","Package":"m/suite","Test":"TestTable/case_2"}`,
		`{"Action":"fail","Package":"m/suite","Test":"TestTable"}`,
		`{"Action":"fail","Package":"m/suite"}`,
		`# m/broken [build failed]`,
		`{"Action":"fail","Package":"m/broken"}`,
		`{"Action":"fail","Package":"m/whole","Test":"TestAnything"}`,
		`{"Action":"fail","Package":"m/whole"}`,
		`{"Action":"fail","Package":"m/unplanned"}`,
	}, "\n")
	p := &plan.Plan{Packages: []plan.PackagePlan{
		{Package: "m/a", Tests: []plan.TestSelection{{Name: "TestSelected"}}},
		{Package: "m/suite", Tests: []plan.TestSelection{{Name: "TestSuite/TestSelectedMethod"}, {Name: "TestTable"}}},
		{Package: "m/broken", Tests: []plan.TestSelection{{Name: "TestX"}}},
		{Package: "m/whole", Whole: true},
	}}
	rep, err := audit.Run(p, strings.NewReader(events))
	if err != nil {
		t.Fatal(err)
	}
	var omitted []string
	for _, f := range rep.Omitted {
		omitted = append(omitted, f.String())
	}
	// Left out: an unselected test, an unselected method of a suite whose
	// other method is selected, and a package the plan does not run at all.
	want := []string{"m/a TestLeftOut", "m/suite TestSuite/TestOtherMethod", "m/unplanned"}
	if !slices.Equal(omitted, want) {
		t.Errorf("omitted %v, want %v", omitted, want)
	}
	if len(rep.Failed) != 8 {
		t.Errorf("%d failures: %v", len(rep.Failed), rep.Failed)
	}

	full, err := audit.Run(&plan.Plan{Full: &plan.FullSuite{Reason: "x"}}, strings.NewReader(events))
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Omitted) != 0 {
		t.Errorf("a full-suite plan omits %v", full.Omitted)
	}
	if _, err := audit.Run(p, strings.NewReader("ok  \tm/a\t0.1s\n")); err == nil {
		t.Error("plain go test output was accepted")
	}
}
