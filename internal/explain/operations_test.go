//go:build go1.27

package explain

import (
	"strings"
	"testing"
)

func TestIncompleteObservations(t *testing.T) {
	p := Comparison{Cases: []Case{
		{Name: "A", Status: incompleteFlow, Fields: []string{"x=1"}, Rows: []string{"one"}, Checks: []string{"check"}},
		{Name: "B", Status: unsupportedTable, Fields: []string{"x=unknown"}, Rows: []string{"two"}, Checks: []string{"check"}},
		{Name: "C", Status: incompleteFlow, Fields: []string{"x=2"}, Outcomes: []string{"branch"}, Checks: []string{"check"}},
		{Name: "D", Status: blockedMutation, Operations: []string{"Read"}, Checks: []string{"check"}},
	}}
	p.compare()
	for i, c := range p.Cases {
		if c.CoveredBy != "" || len(p.Cover) != 0 {
			t.Fatalf("reduction from partial evidence: %+v", p)
		}
		if i < 2 {
			if c.Class != "inconclusive" || len(c.Distinguishes) > 0 {
				t.Errorf("unknown field or row used as evidence: %+v", c)
			}
		} else if c.Class != "distinct" || len(c.Distinguishes) != 1 || c.Distinguishes[0] != []string{"observe branch", "operation Read"}[i-2] {
			t.Errorf("missing independent evidence: %+v", c)
		}
	}
}

func TestRepeatedSetupAndReachedOperations(t *testing.T) {
	dir := module(t, map[string]string{
		"read.go": `package shop
var Shared int
func Read() int {return Shared}
`,
		"read_test.go": `package shop
import ("strconv"; "testing")
func TestRepeat(t *testing.T) {
 for i:=range 2 { t.Run(strconv.Itoa(i),func(t *testing.T) {
  Shared=1
  if Read()!=1{t.Fail()}
 }) }
}
func TestIndependent(t *testing.T) {
 for i:=range 2 { t.Run(strconv.Itoa(i),func(t *testing.T) {
  if Read()!=0{t.Fail()}
 }) }
}
func TestIndexed(t *testing.T) {
 for i:=range 2 { t.Run(strconv.Itoa(i),func(t *testing.T) {
  Shared=i
  if Read()!=i{t.Fail()}
 }) }
}
func check(s string) error {return nil}
func TestCallback(t *testing.T) {
 cb:=func(){ if err:=check("sensitive"); err!=nil { t.Fail() } }
 cb()
 if Read()!=0{t.Fail()}
}
func TestLeft(t *testing.T){left:=Read(); t.Log("first"); if left!=0{t.Fail()}}
func TestRight(t *testing.T){right:=Read(); t.Log("second"); if right!=0{t.Fail()}}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	if len(p.Cases) != 9 || len(p.Cover) > 0 {
		t.Fatalf("unexpected run: %+v", p)
	}
	for _, c := range p.Cases {
		root, _, _ := strings.Cut(c.Name, "/")
		if c.Status != incompleteFlow || c.CoveredBy != "" {
			t.Errorf("unexpected match: %+v", c)
		}
		if root != "TestRepeat" && c.Repetition != nil {
			t.Errorf("spurious repetition: %+v", c)
		}
		switch root {
		case "TestRepeat":
			x := c.Repetition
			if c.Class != "stateful repetition" || x == nil || x.Global != "shop.Shared" || x.Count != 2 || len(x.Peers) != 1 || x.Peers[0] == c.Name {
				t.Errorf("missing repeated write: %+v", c)
			}
		case "TestCallback":
			if c.Class != "distinct" || len(c.Distinguishes) == 0 || !strings.Contains(strings.Join(c.Distinguishes, " "), "shop.check") || strings.Contains(strings.Join(c.Operations, " "), "sensitive") {
				t.Errorf("callback evidence: %+v", c)
			}
		case "TestIndependent", "TestLeft", "TestRight":
			if c.Class != "inconclusive" {
				t.Errorf("label, local name or log changed classification: %+v", c)
			}
		}
	}
}

func TestPrivateTableBuilders(t *testing.T) {
	dir := module(t, map[string]string{
		"lookup.go": `package shop
import "net"
var words=[]string{"x"}
var names=build()
func build() map[string]struct{} {
 m:=make(map[string]struct{})
 for _,w:=range words {m[w]=struct{}{}}
 return m
}
var networks=func()[]*net.IPNet{
 _,n,_:=net.ParseCIDR("192.0.2.0/24")
 return []*net.IPNet{n}
}()
var mutable=[]string{"y"}
var other=func()map[string]struct{}{m:=map[string]struct{}{};for _,w:=range mutable{m[w]=struct{}{}};return m}()
func replace(){mutable[0]="z"}
func Lookup(s string)bool{_,ok:=names[s];return ok}
func Other(s string)bool{_,ok:=other[s];return ok}
func Matches(ip net.IP)bool{for _,n:=range networks{if n.Contains(ip){return true}};return false}
`,
		"lookup_test.go": `package shop
import ("net";"testing")
func TestLookup(t *testing.T){if !Lookup("x"){t.Fail()}}
func TestOther(t *testing.T){if !Other("y"){t.Fail()}}
func TestMatches(t *testing.T){if !Matches(net.ParseIP("192.0.2.1")){t.Fail()}}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Packages[0].Cases {
		want := "pass"
		if c.Name == "TestOther" {
			want = incompleteFlow
		}
		if c.Status != want {
			t.Errorf("%s status %s, want %s: %v", c.Name, c.Status, want, c.FlowLimits)
		}
	}
}

func TestBlockedMutations(t *testing.T) {
	dir := module(t, map[string]string{
		"p.go": `package shop
func First(v []int) int {
 if len(v)==0{return 0}
 return v[0]
}
func Enabled(v bool)bool{if v{return true};return false}
`,
		"p_test.go": `package shop
import "testing"
func TestIndex(t *testing.T){if First(nil)!=0{t.Fail()};if !Enabled(true){t.Fail()}}
func TestParent(t *testing.T){
 if !Enabled(true){t.Fatal("setup failed")}
 t.Run("child",func(t *testing.T){if First([]int{5})!=5{t.Fail()}})
}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir, Mutate: true})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	if len(p.Cover) > 0 || len(p.Cases) != 2 || len(p.Limits) > 0 {
		t.Fatalf("unexpected comparison: %+v", p)
	}
	for _, c := range p.Cases {
		reason := "index out of range"
		if c.Name == "TestParent/child" {
			reason = "parent failed before subtest"
		}
		if c.Status != blockedMutation || c.CoveredBy != "" || len(c.Blocked) != 1 || !strings.Contains(c.Blocked[0], reason) || c.Mutations != 2 || len(c.Kills) != 1 || len(c.Survived) != 0 {
			t.Errorf("blocked condition must be attributed separately: %+v", c)
		}
	}
}

func TestDroppedReadsKeepIndependentColumns(t *testing.T) {
	dir := module(t, map[string]string{
		"p.go": `package shop
func Valid(i int) bool {return i>0}
`,
		"p_test.go": `package shop
import "testing"
func TestBudget(t *testing.T) {
 for _,row:=range []struct{kept, dropped int}{{1,2}} {
  for range 8192 {Valid(row.kept)}
  if !Valid(row.dropped) {t.Fail()}
 }
}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	c := p.Cases[0]
	if c.Status != unsupportedTable || c.Class != "inconclusive" || len(p.Cover) != 0 ||
		len(c.Fields) != 2 || c.Fields[0] != "dropped=unknown" || !strings.HasPrefix(c.Fields[1], "kept=") || c.Fields[1] == "kept=unknown" {
		t.Errorf("lost known value or trusted dropped data: %+v", c)
	}
}
