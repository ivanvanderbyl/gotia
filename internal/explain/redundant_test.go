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
import ("testing"; "log/slog")
func TestA(t *testing.T) { got:=Fee(10); if got!=2{t.Fatal(got)} }
func TestALog(t *testing.T){ if got:=Fee(2);got!=2{slog.Error("wrong fee")} }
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
        label:=tc.name
        t.Run(label,func(t *testing.T){t.Parallel();if got:=Fee(tc.n);got!=tc.want{t.Error(got)}})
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
	if len(cases) != 13 || len(p.Cover) == 0 || len(p.Limits) > 0 {
		t.Fatalf("unexpected cases: %+v", p)
	}
	for name, want := range map[string]string{
		"TestALog": "incidental",
		"TestA":    "subsumed", "TestBoth": "unique", "TestSmall": "representative", "TestSmallCopy": "duplicate",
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

func TestLeafDiscovery(t *testing.T) {
	dir := module(t, map[string]string{
		"value.go": `package shop
func Value(n int) int {return n}
`,
		"value_test.go": `package shop
import ("testing"; "fmt")
func TestOutput(t *testing.T){
 t.Run("print",func(t *testing.T){if Value(1)!=1{t.Fail()}; fmt.Print("one")})
 t.Run("skip",func(t *testing.T){fmt.Print("skip"); t.SkipNow()})
 t.Run("other",func(t *testing.T){t.Log("\x16--- FAIL: TestOutput/other (0.00s)"); if Value(2)!=2{t.Fail()}})
}
func TestPaths(t *testing.T){
 t.Run("a",func(t *testing.T){if Value(3)!=3{t.Fail()}})
 t.Run("a/b",func(t *testing.T){if Value(4)!=4{t.Fail()}})
}
func TestNested(t *testing.T){
 t.Run("c",func(t *testing.T){t.Run("d",func(t *testing.T){t.Parallel(); if Value(5)!=5{t.Fail()}})})
}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	want := map[string]string{
		"TestOutput/print": "pass", "TestOutput/skip": "skip", "TestOutput/other": "pass",
		"TestPaths/a": "unstable subtests", "TestPaths/a/b": "unstable subtests", "TestNested/c/d": "pass",
	}
	for _, c := range p.Cases {
		if c.Status != want[c.Name] || c.CoveredBy != "" || len(c.Assertions) != 0 && c.Status != "pass" {
			t.Errorf("incorrect leaf evidence: %+v", c)
		}
		delete(want, c.Name)
	}
	if len(want) != 0 || len(p.Cover) != 0 || len(p.Limits) != 0 {
		t.Errorf("missing leaves: %v, cover: %v, limits: %v", want, p.Cover, p.Limits)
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
			// The callback is opaque, but only this case called Run.
			if c.Class != "distinct" || c.Status != unsupportedTable || len(c.Distinguishes) == 0 || c.CoveredBy != "" || len(c.Functions) == 0 || len(p.Cover) != 0 {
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

func TestRangeInputs(t *testing.T) {
	dir := module(t, map[string]string{
		"item.go": `package shop
type Code string
func (c Code) Valid() bool {switch c {case "a","b":return true};return false}
type Item struct { Code Code }
func (v *Item) Take() bool { ok:=v.Code.Valid();v.Code="";return ok }
func Accept(s string) bool { return len(s)>0 }
func Space(b []byte) bool { return cap(b)>len(b) }
`,
		"item_test.go": `package shop
import "testing"
func TestAssign(t *testing.T){
 type row struct{name,s string}
 var r row
 for _,r=range []row{{"first","m"},{"second","n"},{"third","m"}}{
  t.Run(r.name,func(t *testing.T){if !Accept(r.s){t.Fail()}})
 }
 _=Accept(r.s)
}
func TestSpace(t *testing.T){
 for _,r:=range []struct{name string; b []byte}{{"small",make([]byte,0,1)},{"large",make([]byte,0,64)}}{
  t.Run(r.name,func(t *testing.T){if !Space(r.b){t.Fail()}})
 }
}
func TestReceiver(t *testing.T){
 for _,r:=range []struct{name string;code Code;want bool}{{"first","a",true},{"second","b",true},{"third","a",true}}{
  t.Run(r.name,func(t *testing.T){t.Parallel(); if got:=r.code.Valid();got!=r.want{t.Fail()}})
 }
}
func TestDirect(t *testing.T){
 for _,code:=range []Code{"a","b","a"}{
  t.Run(string(code),func(t *testing.T){if !code.Valid(){t.Fail()}})
 }
}
func TestPointer(t *testing.T){
 for _,r:=range []struct{item Item}{{Item{"a"}},{Item{"b"}}}{
  t.Run(string(r.item.Code),func(t *testing.T){
   if !r.item.Take(){t.Fail()}
   if r.item.Code!=""{t.Fail()}
  })
 }
}
func TestMap(t *testing.T){
 for key,want:=range map[string]bool{"x":true,"y":true}{
  t.Run(key,func(t *testing.T){if Accept(key)!=want{t.Fail()}})
 }
}
func TestValue(t *testing.T){
 for name,s:=range map[string]string{"first":"x","second":"y","third":"x"}{
  t.Run(name,func(t *testing.T){if !Accept(s){t.Fail()}})
 }
}
func TestDeref(t *testing.T){
 a,b:="a","b"
 for _,r:=range []struct{value *string}{{&a},{&b}}{
  t.Run(*r.value,func(t *testing.T){if !Accept(*r.value){t.Fail()}})
 }
}
func TestSetup(t *testing.T){
 for _,s:=range []string{"m","n"}{
  ok:=Accept(s)
  t.Run(s,func(t *testing.T){if !ok{t.Fail()}})
 }
}
func TestShortCircuit(t *testing.T){
 for _,r:=range []struct{name string;check bool;input string}{{"checked",true,"a"},{"skipped",false,"b"}}{
  t.Run(r.name,func(t *testing.T){if r.check && !Accept(r.input){t.Fail()}})
 }
}
func TestSlice(t *testing.T){
 for _,s:=range []string{"x","y","x"}{
  t.Run(s,func(t *testing.T){if !Accept(s){t.Fail()}})
 }
}
`})
	result, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]Case{}
	for _, c := range result.Packages[0].Cases {
		cases[c.Name] = c
		if c.Name == "TestShortCircuit/skipped" {
			continue
		}
		if c.Status != "pass" || len(c.Fields) == 0 {
			t.Errorf("missing input for %s: %s %v", c.Name, c.Status, c.FlowLimits)
		}
	}
	if c := cases["TestShortCircuit/skipped"]; c.Status != incompleteFlow || !slices.Contains(c.FlowLimits, "unobserved table input") || c.CoveredBy != "" {
		t.Errorf("accepted an unobserved column: %+v", c)
	}
	for _, pair := range [][2]string{
		{"TestAssign/first", "TestAssign/second"},
		{"TestSpace/small", "TestSpace/large"},
		{"TestReceiver/first", "TestReceiver/second"},
		{"TestPointer/a", "TestPointer/b"},
		{"TestDirect/a", "TestDirect/b"},
		{"TestMap/x", "TestMap/y"},
		{"TestValue/first", "TestValue/second"},
		{"TestSlice/x", "TestSlice/y"},
		{"TestSetup/m", "TestSetup/n"},
		{"TestDeref/a", "TestDeref/b"},
	} {
		a, b := cases[pair[0]], cases[pair[1]]
		if a.Name == "" || b.Name == "" || slices.Equal(a.Fields, b.Fields) || b.CoveredBy == a.Name {
			t.Errorf("indistinguishable %v: %v %v", pair, a.Fields, b.Fields)
		}
	}
	for _, name := range []string{"TestAssign/third", "TestReceiver/third", "TestDirect/a#01", "TestValue/third", "TestSlice/x#01"} {
		if c := cases[name]; c.Class != "duplicate" {
			t.Errorf("expected duplicate %s, got %s %v", name, c.Class, c.Fields)
		}
	}
	if len(cases["TestMap/x"].Rows) != 1 {
		t.Error("key and value should share one row")
	}
}
