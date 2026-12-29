//go:build go1.27

package explain

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestFlowModels(t *testing.T) {
	dir := module(t, map[string]string{
		"models.go": `package shop
import ("bytes";"fmt";"strings")
func Depth(n int)int{if n==0{return 7};return Depth(n-1)}
func Even(n int)bool{if n==0{return true};return Odd(n-1)}
func Odd(n int)bool{if n==0{return false};return Even(n-1)}
func Bump(p *int,n int)int{if n==0{return *p};*p++;return Bump(p,n-1)}
type Value interface{Get()int}
type Box struct{N int}
func (b Box)Get()int{return b.N}
type Options struct{V Value; Other int}
func Read(o Options)int{o.Other=10;return o.V.Get()}
func Format(n int)string{
 var b strings.Builder
 b.WriteString("fee")
 fmt.Fprintf(&b,"%d",n)
 return b.String()
}
func Bytes(n int)string{
 var b bytes.Buffer
 fmt.Fprint(&b,n)
 return b.String()
}
func Equal(x,y int)bool{return x+y>0}
func Positive(x *int)bool{return *x>0}
func Size(n,c int)int{b:=make([]byte,n,c);return len(b)+cap(b)}
`,
		"models_test.go": `package shop
import "testing"
func TestSizeA(t *testing.T){if Size(2,70)<=0{t.Fail()}}
func TestSizeB(t *testing.T){if Size(3,70)<=0{t.Fail()}}
func TestSizeC(t *testing.T){if Size(2,71)<=0{t.Fail()}}
func TestDepthA(t *testing.T){if Depth(2)!=7{t.Fail()}}
func TestDepthB(t *testing.T){if Depth(3)!=7{t.Fail()}}
func TestDepthCopy(t *testing.T){if Depth(2)!=7{t.Fail()}}
func TestMutual(t *testing.T){if !Even(4){t.Fail()}}
func TestMutable(t *testing.T){n:=0;if Bump(&n,2)!=2{t.Fail()}}
func TestFieldA(t *testing.T){if Read(Options{V:Box{1},Other:2})<1{t.Fail()}}
func TestFieldB(t *testing.T){if Read(Options{V:Box{2},Other:2})<1{t.Fail()}}
func TestBuilderA(t *testing.T){if len(Format(1))!=4{t.Fail()}}
func TestBuilderB(t *testing.T){if len(Format(2))!=4{t.Fail()}}
func TestBufferA(t *testing.T){if len(Bytes(1))!=1{t.Fail()}}
func TestBufferB(t *testing.T){if len(Bytes(2))!=1{t.Fail()}}
type row struct{x,y int}
func TestRowsA(t *testing.T){for _,tc:=range []row{{1,3},{2,4}}{if !Equal(tc.x,tc.y){t.Fail()}}}
func TestRowsB(t *testing.T){for _,tc:=range []row{{1,4},{2,3}}{if !Equal(tc.x,tc.y){t.Fail()}}}
func TestRowsCopy(t *testing.T){for _,tc:=range []row{{2,4},{1,3}}{if !Equal(tc.x,tc.y){t.Fail()}}}
func TestPointer(t *testing.T){
 for _,tc:=range []struct{name string;n int}{{"a",1},{"b",2}}{
 t.Run(tc.name,func(t *testing.T){t.Parallel();if !Positive(&tc.n){t.Fail()}})
 }
}
`,
	})
	run := func() *Redundancy {
		r, err := Redundant(RedundantOptions{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := run()
	byName := map[string]Case{}
	for _, c := range r.Packages[0].Cases {
		byName[c.Name] = c
		if c.Name == "TestMutable" {
			if c.Status != incompleteFlow || c.CoveredBy != "" || len(c.FlowLimits) == 0 {
				t.Errorf("unsafe recursion %+v", c)
			}
			continue
		}
		if c.Status != "pass" {
			t.Errorf("unsupported case %+v", c)
		}
	}
	if len(byName) != 19 {
		t.Fatalf("got %d cases", len(byName))
	}
	for _, name := range []string{"TestSizeA", "TestSizeB", "TestSizeC"} {
		if c := byName[name]; c.Class != "unique" {
			t.Errorf("lost slice length or capacity: %+v", c)
		}
	}
	for _, prefix := range []string{"TestDepth", "TestField", "TestBuilder", "TestBuffer"} {
		a, b := byName[prefix+"A"], byName[prefix+"B"]
		if slices.Equal(a.Assertions, b.Assertions) || a.CoveredBy != "" || b.CoveredBy != "" {
			t.Errorf("lost inputs %s: %+v %+v", prefix, a, b)
		}
	}
	if !strings.Contains(strings.Join(byName["TestFieldA"].Flows, " "), "Box).Get") {
		t.Errorf("wrong receiver %+v", byName["TestFieldA"])
	}
	for _, prefix := range []string{"TestDepth", "TestRows"} {
		if c := byName[prefix+"Copy"]; c.Class != "duplicate" || c.CoveredBy != prefix+"A" {
			t.Errorf("missed copy %+v", c)
		}
	}
	a, b := byName["TestRowsA"], byName["TestRowsB"]
	if !slices.Equal(a.Fields, b.Fields) || len(a.Rows) != 2 || slices.Equal(a.Rows, b.Rows) || b.Class != "unique" {
		t.Errorf("mixed rows %+v %+v", a, b)
	}
	if slices.Equal(byName["TestPointer/a"].Fields, byName["TestPointer/b"].Fields) {
		t.Error("missed pointer arguments")
	}
	if !reflect.DeepEqual(r, run()) {
		t.Error("unstable report")
	}
}

func TestDistinguishingEvidence(t *testing.T) {
	makeCase := func(name string, obs ...string) Case {
		return Case{Name: name, Status: incompleteFlow, Functions: []string{"f"}, Outcomes: obs, Checks: []string{"check"}, FlowLimits: []string{"unresolved"}}
	}
	// A requires both observations to rule out every single covering peer.
	p := Comparison{Cases: []Case{makeCase("A", "x", "y"), makeCase("B", "x"), makeCase("C", "y"), makeCase("D", "x")}}
	p.Cases[2].Status = "pass"
	p.Cases[2].Assertions = []string{"complete"}
	p.Cases[2].FlowLimits = nil
	p.compare()
	if p.Cases[0].Class != "distinct" || len(p.Cases[0].Distinguishes) != 2 || len(p.Cover) != 0 {
		t.Fatalf("%+v", p)
	}
	for _, c := range p.Cases {
		if c.CoveredBy != "" || c.Name != "A" && len(c.Distinguishes) != 0 {
			t.Errorf("bad negative evidence %+v", c)
		}
	}
	for _, limit := range []bool{true, false} {
		q := Comparison{Cases: []Case{makeCase("A", "x"), makeCase("B", "y")}}
		if limit {
			q.Limits = []string{"test limit reached"}
		} else {
			q.Cases[1].Status = "skip"
		}
		q.compare()
		if q.Cases[0].Class != "inconclusive" || len(q.Cases[0].Distinguishes) > 0 {
			t.Errorf("used partial run %+v", q)
		}
	}
}

func TestReadOnlyGlobalProof(t *testing.T) {
	dir := module(t, map[string]string{
		"calc.go": `package shop
var factor=2
var prices=map[string]int{"a":1}
var overwritten=[]int{1}
var escaped=[]int{1}
var edited=1
func change(xs []int){xs[0]=2}
func neverRun(){change(escaped);overwritten[0]++;edited=2}
func sum(m map[string]int)int{n:=0;for _,x:=range m{n+=x};return n}
func Price()int{return factor*sum(prices)}
func Changed()int{return overwritten[0]+edited}
func Escaped()int{return escaped[0]}
func Fee()int{return 2}
`,
		"calc_test.go": `package shop
import("testing";"strings")
func TestFixed(t *testing.T){if Price()!=2{t.Fail()}}
func TestEdited(t *testing.T){if Changed()!=2{t.Fail()}}
func TestEscaped(t *testing.T){if Escaped()!=1{t.Fail()}}
func TestBefore(t *testing.T){var b strings.Builder; b.WriteString("a");v:=b.String();b.WriteString("b");_=b.String();if len(v)>Fee(){t.Fail()}}
func TestAfter(t *testing.T){var b strings.Builder; b.WriteString("a");_=b.String();b.WriteString("b");v:=b.String();if len(v)>Fee(){t.Fail()}}
func TestTable(t *testing.T){
 for _,tc:=range []struct{name string; n int}{{"a",2},{"b",2}}{
 t.Run(tc.name,func(t *testing.T){if Changed()!=tc.n{t.Fail()}})
 }
}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	cases := map[string]Case{}
	details := map[string]PartialFlow{}
	for _, flow := range p.PartialFlows {
		details[flow.ID] = flow
	}
	for _, c := range p.Cases {
		cases[c.Name] = c
		for _, id := range c.PartialIDs {
			f, ok := details[id]
			if !ok || !slices.Contains(c.Assertions, f.Assertion) || len(f.Limits) == 0 || f.Site == "" {
				t.Errorf("invalid partial flow %+v", f)
			}
		}
	}
	if len(cases) != 7 {
		t.Fatalf("missing tests %+v", p)
	}
	fixed := cases["TestFixed"]
	if fixed.Status != "pass" || !strings.Contains(strings.Join(fixed.Flows, " "), "shop.prices (read-only)") {
		t.Errorf("read-only proof %+v", fixed)
	}
	for _, name := range []string{"TestEscaped", "TestEdited", "TestTable/a", "TestTable/b"} {
		c := cases[name]
		if c.Status != incompleteFlow || len(c.PartialIDs) != 1 || c.CoveredBy != "" || !strings.Contains(strings.Join(c.FlowLimits, " "), "mutable global") {
			t.Errorf("missing mutation %+v", c)
		}
	}
	if !slices.Equal(cases["TestTable/a"].PartialIDs, cases["TestTable/b"].PartialIDs) || cases["TestTable/a"].Class != "inconclusive" {
		t.Error("identical unresolved cases must share details but remain inconclusive")
	}
	before, after := cases["TestBefore"], cases["TestAfter"]
	if before.Status != "pass" || after.Status != "pass" || slices.Equal(before.Assertions, after.Assertions) {
		t.Errorf("builder snapshots: %+v %+v", before, after)
	}
}

func TestGlobalConsumers(t *testing.T) {
	dir := module(t, map[string]string{
		"g.go": `package shop
import("errors";"regexp";"bytes")
var ErrFixed=errors.New("same")
var ErrOther=errors.New("same")
var ErrReset=errors.New("same")
var ErrEscaped=errors.New("same")
var prefix=[]byte("a")
var re=regexp.MustCompile("ab")
var other=regexp.MustCompile("a")
var list=[]*regexp.Regexp{regexp.MustCompile("b")}
var altered=regexp.MustCompile("ab")
var leaked=[]*regexp.Regexp{regexp.MustCompile("a")}
func Match(s string)bool{
 p:=re
 if len(s)==1{p=other}
 for _,pat:=range list{if pat.MatchString(s)&&p.MatchString(s){return bytes.HasPrefix([]byte(s),prefix)}}
 return false
}
func observe(e error)bool{return e!=nil}
func Fixed()bool{return observe(ErrFixed)}
func Other()bool{return observe(ErrOther)}
func Reset()bool{return observe(ErrReset)}
func Escaped()bool{return observe(ErrEscaped)}
func Changed()bool{return altered.MatchString("ab")}
func Leaked()bool{for _,p:=range leaked{return p.MatchString("ab")};return false}
func never(){p:=altered;p.Longest();for _,v:=range leaked{v.Longest()}}
`,
		"g_test.go": `package shop_test
import("testing";"shop")
func never(){shop.ErrReset=nil;_=&shop.ErrEscaped}
func TestMatch(t *testing.T){if !shop.Match("ab"){t.Fail()}}
func TestFixed(t *testing.T){if !shop.Fixed(){t.Fail()}}
func TestOther(t *testing.T){if !shop.Other(){t.Fail()}}
func TestReset(t *testing.T){if !shop.Reset(){t.Fail()}}
func TestEscape(t *testing.T){if !shop.Escaped(){t.Fail()}}
func TestChanged(t *testing.T){if !shop.Changed(){t.Fail()}}
func TestLeaked(t *testing.T){if !shop.Leaked(){t.Fail()}}
`})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	cases := r.Packages[0].Cases
	if len(cases) != 7 {
		t.Fatal(len(cases))
	}
	for _, c := range cases {
		switch c.Name {
		case "TestMatch", "TestFixed", "TestOther":
			if c.Status != "pass" || c.Class != "unique" {
				t.Errorf("%s %s %s %v", c.Name, c.Class, c.Status, c.FlowLimits)
			}
		default:
			if c.Status != incompleteFlow || c.CoveredBy != "" {
				t.Errorf("missed write through %s: %s", c.Name, c.Status)
			}
		}
	}
}

func TestBuiltinMutations(t *testing.T) {
	dir := module(t, map[string]string{
		"buf.go": `package shop
func Check(p []byte)bool{return len(p)>0}
func Count(m map[int]int)bool{return len(m)==1}
func Write(n,offset int)int{b:=make([]int,2);_ = append(b[offset:offset],n);return b[0]+b[1]}
`,
		"buf_test.go": `package shop
import "testing"
func TestAppendA(t *testing.T){if Write(9,0)<=0{t.Fail()}}
func TestAppendB(t *testing.T){if Write(10,0)<=0{t.Fail()}}
func TestAppendC(t *testing.T){if Write(9,1)<=0{t.Fail()}}
func TestCopyA(t *testing.T){p:=make([]byte,1);copy(p,"a");if !Check(p){t.Fail()}}
func TestCopyB(t *testing.T){p:=make([]byte,1);copy(p,"b");if !Check(p){t.Fail()}}
func TestClear(t *testing.T){p:=make([]byte,1);clear(p);if !Check(p){t.Fail()}}
func TestDeleteA(t *testing.T){m:=map[int]int{1:1,2:2};delete(m,1);if !Count(m){t.Fail()}}
func TestDeleteB(t *testing.T){m:=map[int]int{1:1,2:2};delete(m,2);if !Count(m){t.Fail()}}
`})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Packages[0].Cases {
		if c.Class != "unique" || !strings.Contains(strings.Join(c.Flows, " "), " write") {
			t.Errorf("missing write: %s %s %v", c.Name, c.Class, c.Flows)
		}
	}
}

// Use an offline dependency with the same exported signatures. Its body
// is unavailable to SSA, just as it would be in a consuming module.
func TestDependencyObservations(t *testing.T) {
	dir := module(t, map[string]string{
		"item.go": `package shop
func Check(n int)bool{return n>0}
`,
		"item_test.go": `package shop
import("testing";"github.com/stretchr/testify/assert")
func never(){assert.ErrChanged=nil}
func TestSentinel(t *testing.T){if assert.ErrFixed==nil || !Check(1){t.Fail()}}
func TestReassigned(t *testing.T){if assert.ErrChanged==nil || !Check(1){t.Fail()}}
func TestValue(t *testing.T){v:=1;assert.Equal(t,&v,&v);if !Check(v){t.Fail()}}
func TestDestination(t *testing.T){v:=1;assert.ErrorAs(t,assert.ErrFixed,&v);if !Check(v){t.Fail()}}
func TestGuards(t *testing.T){
 for _,r:=range []struct{name string; skip bool; input any}{{"a",false,"abc"},{"b",false,"abd"}}{
  t.Run(r.name,func(t *testing.T){
   if r.skip{return}
   s:=r.input.(string)
   if !Check(len(s[:2])){t.Fail()}
  })
 }
}
`})
	dep := filepath.Join(dir, "assert")
	if err := os.Mkdir(dep, 0755); err != nil {
		t.Fatal(err)
	}
	for path, src := range map[string]string{
		"go.mod":        "module shop\n\ngo 1.27\nrequire github.com/stretchr/testify/assert v0.0.0\nreplace github.com/stretchr/testify/assert => ./assert\n",
		"assert/go.mod": "module github.com/stretchr/testify/assert\n\ngo 1.27\n",
		"assert/assert.go": `package assert
import "errors"
type TestingT interface{Errorf(string,...any)}
var ErrFixed=errors.New("fixed")
var ErrChanged=errors.New("changed")
func Equal(t TestingT,a,b any,msg ...any)bool{return a==b}
func ErrorAs(t TestingT,err error,target any,msg ...any)bool{return true}
`} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Packages[0].Cases) != 6 {
		t.Fatal("missing cases")
	}
	for _, c := range r.Packages[0].Cases {
		switch c.Name {
		case "TestReassigned", "TestDestination":
			if c.Status != incompleteFlow || c.CoveredBy != "" {
				t.Errorf("unsafe proof %s %s", c.Name, c.Status)
			}
		default:
			if c.Status != "pass" || c.Class != "unique" {
				t.Errorf("%s %s %v", c.Name, c.Class, c.FlowLimits)
			}
		}
	}
}
