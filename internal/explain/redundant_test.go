//go:build go1.27

package explain

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestComparison(t *testing.T) {
	test := func(name string, duration time.Duration, kills ...string) Case {
		return Case{Name: name, Status: "pass", Duration: duration, Functions: []string{"fee"}, Assertions: []string{"amount"}, Kills: kills}
	}
	p := Comparison{Cases: []Case{
		test("TestAC", 2, "a", "c"), test("TestAB", 12, "a", "b"), test("TestBC", 2, "b", "c"),
		test("TestA", 3, "a"), test("TestCopy", 16, "a", "b"), test("TestD", 1, "d"),
		{Name: "TestSmoke", Status: "pass", Functions: []string{"fee"}},
		{Name: "TestOther", Status: "pass"},
	}}
	p.compare()
	want := map[string]string{"TestAC": "overlapping", "TestAB": "representative", "TestBC": "overlapping",
		"TestA": "subsumed", "TestCopy": "duplicate", "TestD": "unique", "TestSmoke": "incidental", "TestOther": "inconclusive"}
	for _, c := range p.Cases {
		if c.Class != want[c.Name] {
			t.Errorf("%s: %s, want %s", c.Name, c.Class, want[c.Name])
		}
	}
	if !slices.Equal(p.Cover, []string{"TestAC", "TestBC", "TestD", "TestOther", "TestSmoke"}) {
		t.Errorf("cover: %v", p.Cover)
	}
}

func module(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = "module shop\n\ngo 1.27\n"
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRedundant(t *testing.T) {
	dir := module(t, map[string]string{
		"fee.go": `package shop
func Fee(x int) int {
    if x>10{return 5}
    return 2
}
`,
		"quote.go": `package shop
type Quote struct{ Total,Tax int }
func Price(x int) Quote {return Quote{Fee(x),Fee(x)}}
`,
		"fee_test.go": `package shop
import "testing"
func TestA(t *testing.T) { got:=Fee(10); if got!=2{t.Fatal(got)} }
func TestBoth(t *testing.T) { if Fee(10)!=2 {t.Fail()}; if Fee(11)!=5 {t.Fail()} }
func TestSmall(t *testing.T){ if got:=Fee(2);got!=2{t.Fatal(got)} }
func TestSmallCopy(t *testing.T){ if actual:=Fee(2);actual!=2{t.Errorf("got %d",actual)} }
func TestSmoke(t *testing.T){ Fee(10) }
func TestTotal(t *testing.T){ q:=Price(10); if q.Total!=2{t.Error(q)} }
func TestTax(t *testing.T){ q:=Price(10); if q.Tax!=2{t.Error(q)} }
func TestTable(t *testing.T){
    for _,tc:=range []struct{name string; n,want int}{
        {"a [0]",1,2},{"b+",1,2},{"c",4,2},{"nested/d",12,5},
    }{
        t.Run(tc.name,func(t *testing.T){t.Parallel();if got:=Fee(tc.n);got!=tc.want{t.Error(got)}})
    }
}
`,
		"external_test.go": `package shop_test
import("testing"; "shop")
func TestOutside(t *testing.T){if shop.Fee(10)!=2{t.Fail()}}
`,
	})
	opts := RedundantOptions{Dir: dir, Mutate: true}
	r, err := Redundant(opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Packages) != 1 {
		t.Fatalf("packages: %+v", r)
	}
	p := r.Packages[0]
	cases := map[string]Case{}
	for _, c := range p.Cases {
		cases[c.Name] = c
	}
	if len(cases) != 12 || len(p.Cover) == 0 || len(p.Limits) > 0 {
		t.Fatalf("unexpected cases: %+v", p)
	}
	for name, want := range map[string]string{
		"TestA": "subsumed", "TestBoth": "unique", "TestSmall": "representative", "TestSmallCopy": "duplicate",
		"TestTable/a_[0]": "representative", "TestTable/b+": "duplicate", "TestTable/c": "unique",
		"TestTable/nested/d": "unique", "TestSmoke": "incidental", "TestTax": "unique", "TestTotal": "unique",
		"TestOutside": "subsumed",
	} {
		if c := cases[name]; c.Class != want {
			t.Errorf("%s: %+v, want %s", name, c, want)
		}
	}
	for _, name := range []string{"TestA", "TestBoth", "TestOutside", "TestTotal", "TestTax"} {
		if c := cases[name]; len(c.Kills) != 2 || c.Mutations != 2 {
			t.Errorf("%s: mutations %+v", name, c)
		}
	}
	if cases["TestA"].CoveredBy != "TestBoth" || cases["TestSmallCopy"].CoveredBy != "TestSmall" || len(cases["TestSmoke"].Kills) != 0 {
		t.Error("incorrect attribution")
	}
	if len(cases["TestTable/b+"].Fields) != 2 {
		t.Errorf("missing row values: %+v", cases["TestTable/b+"])
	}
	again, err := Redundant(opts)
	if err != nil || !reflect.DeepEqual(r, again) {
		t.Fatalf("non-reproducible report: %v", err)
	}
	opts.MaxTests = 1
	opts.Timings = true
	opts.Mutate = false
	limited, err := Redundant(opts)
	if err != nil {
		t.Fatal(err)
	}
	one := limited.Packages[0]
	if len(one.Cases) != 1 || one.Cases[0].Duration == 0 || len(one.Limits) == 0 || len(one.Cover) != 0 {
		t.Errorf("limited report: %+v", one)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 5 {
		t.Errorf("unexpected working tree: %v %v", files, err)
	}
}

func TestUnreliableCases(t *testing.T) {
	dir := module(t, map[string]string{
		"run.go": `package shop
func Run(x int) int {if x!=0{panic("bad")};return x}
func Wait(x int) int {if x!=0{select{}};return x}
`,
		"run_test.go": `package shop
import("testing"; "time")
func TestPanic(t *testing.T){ if Run(0)!=0{t.Fail()} }
func TestSkip(t *testing.T){ t.Skip() }
func TestFail(t *testing.T){ t.Error("failure") }
func TestTimeout(t *testing.T){ go func(){time.Sleep(time.Hour)}(); if Wait(0)!=0{t.Fail()} }
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir, Timeout: 500 * time.Millisecond, Mutate: true})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	if len(p.Cases) != 4 || len(p.Cover) > 0 || len(p.Limits) != 2 {
		t.Fatalf("%+v", p)
	}
	for _, c := range p.Cases {
		if c.Class != "inconclusive" || len(c.Kills) != 0 {
			t.Errorf("classified unreliable test: %+v", c)
		}
	}
	if !strings.Contains(strings.Join(p.Limits, " "), "timeout") {
		t.Errorf("missing timeout: %v", p.Limits)
	}
}

func TestStructuredRows(t *testing.T) {
	dir := module(t, map[string]string{
		"same.go": `package shop
func Size(v map[string][]int) int {return len(v)}
func Run(fn func()int)int{return fn()}
`,
		"same_test.go": `package shop
import "testing"
func TestRows(t *testing.T){
    for _,tc:=range []struct{name string; input map[string][]int}{
        {"first", map[string][]int{"a":{1},"b":{2}}},
        {"same",map[string][]int{"b":{2},"a":{1}}},
        {"different",map[string][]int{"a":{1},"b":{3}}},
    }{
        t.Run(tc.name,func(t *testing.T){
            if Size(tc.input)!=2{t.Fatal(tc.name)}
        })
    }
}
func TestOpaque(t *testing.T){
    for _,tc:=range []struct{run func()int}{{func()int{return Size(nil)}}}{
        if Run(tc.run)!=0{t.Error("unexpected size")}
    }
}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	if len(p.Cases) != 4 {
		t.Fatalf("cases: %+v", p)
	}
	for _, c := range p.Cases {
		switch c.Name {
		case "TestOpaque":
			if c.Class != "inconclusive" || len(c.Functions) == 0 || len(p.Cover) != 0 {
				t.Errorf("opaque field: %+v", c)
			}
		case "TestRows/same":
			if c.CoveredBy != "TestRows/first" || c.Class != "duplicate" {
				t.Errorf("map iteration order: %+v", c)
			}
		case "TestRows/different":
			if c.Class != "unique" {
				t.Errorf("different map: %+v", c)
			}
		}
	}
}
