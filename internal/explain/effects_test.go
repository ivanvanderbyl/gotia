//go:build go1.27

package explain

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestStatefulDependencies(t *testing.T) {
	dir := module(t, map[string]string{
		"model.go": `package shop
import("io";"bytes";"encoding/gob";"encoding/json";"crypto/sha256";"hash";"fmt";"strings";"sync";"go/types")
func digest(h hash.Hash) byte{return h.Sum(nil)[0]}
func emitValue(emit func(string), value string){emit(value)}
func Hash(value string) byte{
 h:=sha256.New()
 fmt.Fprintf(h,"start")
 emit:=func(n string){h.Write([]byte(n))}
 emit("header")
 emitValue(emit,value)
 return digest(h)
}
func Copied(s string)byte{h:=sha256.New();io.Copy(h,bytes.NewBufferString(s));return h.Sum(nil)[0]}
func Consumed(s string)byte{h:=sha256.New();r:=strings.NewReader(s);r.ReadByte();io.Copy(h,r);return h.Sum(nil)[0]}
func Snapshot(value string, after bool)byte{
 h:=sha256.New()
 if !after{h.Write([]byte(value))}
 b:=digest(h)
 if after{h.Write([]byte(value))}
 return b
}
var saved hash.Hash
func Escape(value string)byte{h:=sha256.New();saved=h;h.Write([]byte(value));return digest(h)}
func Encode(n int)string{var b bytes.Buffer;enc:=gob.NewEncoder(&b);enc.Encode(n);return b.String()}
func Decode(v string) int{var x int;d:=json.NewDecoder(strings.NewReader(v));_ = d.Decode(&x);return x}
func Lookup(v string)bool{return types.Universe.Lookup(v)!=nil}
func Joined(n int)int{
 ch:=make(chan int,2)
 var wg sync.WaitGroup
 for _,x:=range []int{n,n+1}{
  wg.Go(func(){if x>0{ch<-x}})
 }
 wg.Wait()
 close(ch)
 return <-ch
}
func Unjoined(n int)int{
 ch:=make(chan int,1)
 var wg sync.WaitGroup
 wg.Go(func(){ch<-n})
 x:=<-ch
 wg.Wait()
 close(ch)
 return x
}
func Captured(n int)int{
 op:=func(x int)int{return x+n}
 use:=func(v int)int{return op(v)}
 return use(1)
}
func Through(set func(int), n int){set(n)}
func Forward(n int)int{
 var x int
 set:=func(v int){x=v}
 set(1)
 Through(set,n)
 return x
}
func Reassigned(n int)int{
 op:=func(x int)int{return x}
 use:=func(v int)int{return op(v)}
 op=func(x int)int{return x+n}
 return use(1)
}
type handler struct{visit func(int)}
func newHandler(visit func(int))*handler{return &handler{visit:visit}}
func(h *handler)run(n int){
 var wg sync.WaitGroup
 wg.Go(func(){var once sync.Once;once.Do(func(){h.visit(n)})})
 wg.Wait()
}
func Callback(n int)int{
 var mu sync.Mutex
 var x int
 h:=newHandler(func(v int){mu.Lock();x=v;mu.Unlock()})
 h.run(n)
 return x
}
func Replace(n int)int{
 var x int
 h:=newHandler(func(v int){x=v})
 h.visit=func(v int){x=v+1}
 h.run(n)
 return x
}
`,
		"model_test.go": `package shop
import "testing"
func TestCopiedA(t *testing.T){if int(Copied("a"))<0{t.Fail()}}
func TestCopiedB(t *testing.T){if int(Copied("b"))<0{t.Fail()}}
func TestConsumed(t *testing.T){if int(Consumed("a"))<0{t.Fail()}}
func TestHashA(t *testing.T){if int(Hash("a"))<0{t.Fail()}}
func TestHashB(t *testing.T){if int(Hash("b"))<0{t.Fail()}}
func TestHashCopy(t *testing.T){if int(Hash("a"))<0{t.Fail()}}
func TestSnapshotA(t *testing.T){if int(Snapshot("a",false))<0{t.Fail()}}
func TestSnapshotB(t *testing.T){if int(Snapshot("a",true))<0{t.Fail()}}
func TestEscape(t *testing.T){if int(Escape("a"))<0{t.Fail()}}
func TestEncodeA(t *testing.T){if len(Encode(1))==0{t.Fail()}}
func TestEncodeB(t *testing.T){if len(Encode(2))==0{t.Fail()}}
func TestDecodeA(t *testing.T){if Decode("1")<0{t.Fail()}}
func TestDecodeB(t *testing.T){if Decode("2")<0{t.Fail()}}
func TestLookupA(t *testing.T){if !Lookup("string"){t.Fail()}}
func TestLookupB(t *testing.T){if !Lookup("bool"){t.Fail()}}
func TestJoinedA(t *testing.T){if Joined(1)<=0{t.Fail()}}
func TestJoinedB(t *testing.T){if Joined(2)<=0{t.Fail()}}
func TestJoinedZero(t *testing.T){if Joined(-1)!=0{t.Fail()}}
func TestUnjoined(t *testing.T){if Unjoined(2)<=0{t.Fail()}}
func TestCapturedA(t *testing.T){if Captured(1)<=0{t.Fail()}}
func TestCapturedB(t *testing.T){if Captured(2)<=0{t.Fail()}}
func TestForwardA(t *testing.T){if Forward(3)<=0{t.Fail()}}
func TestForwardB(t *testing.T){if Forward(4)<=0{t.Fail()}}
func TestReassigned(t *testing.T){if Reassigned(2)<=0{t.Fail()}}
func TestCallbackA(t *testing.T){if Callback(1)<=0{t.Fail()}}
func TestCallbackB(t *testing.T){if Callback(2)<=0{t.Fail()}}
func TestReplace(t *testing.T){if Replace(1)<=0{t.Fail()}}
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
	if !reflect.DeepEqual(r, run()) {
		t.Fatal("unstable stateful dependencies")
	}
	byName := map[string]Case{}
	for _, c := range r.Packages[0].Cases {
		byName[c.Name] = c
		switch c.Name {
		case "TestConsumed", "TestEscape", "TestReplace", "TestUnjoined", "TestReassigned":
			if c.Status != incompleteFlow || len(c.FlowLimits) == 0 || c.CoveredBy != "" {
				t.Errorf("expected incomplete: %+v", c)
			}
		default:
			if c.Status != "pass" || len(c.Assertions) != 1 {
				t.Errorf("lost dependencies: %+v", c)
			}
		}
	}
	if len(byName) != 27 || len(r.Packages[0].Cover) > 0 {
		t.Fatalf("unexpected cases or cover: %d", len(byName))
	}
	if slices.Equal(byName["TestForwardA"].Assertions, byName["TestForwardB"].Assertions) {
		t.Error("direct closure call masked the forwarded argument")
	}
	for name, source := range map[string]string{"Copied": "io.Copy write", "Hash": "crypto/sha256.New Write", "Snapshot": "Sum snapshot", "Encode": "Encode write", "Decode": "Decode write", "Lookup": "go/types.Universe (lookup)", "Joined": "joined channel", "Captured": "shop.Captured$1", "Callback": "shop.newHandler callback"} {
		a, b := byName["Test"+name+"A"], byName["Test"+name+"B"]
		if slices.Equal(a.Assertions, b.Assertions) || !strings.Contains(strings.Join(a.Flows, " "), source) {
			t.Errorf("%s: %+v %+v", name, a, b)
		}
	}
	if c := byName["TestHashCopy"]; c.CoveredBy != "TestHashA" || c.Class != "duplicate" {
		t.Errorf("missed matching snapshot: %+v", c)
	}
}

// Exercise the same multi-package graph as the planner's integration
// suite, without running the fixture module or depending on line numbers.
// Analyse the assertions in the subtest closure directly. Helper assertions
// require a runtime caller and are covered by the isolated case tests.
func TestPlannerDependencies(t *testing.T) {
	const pkg = "github.com/ivanvanderbyl/gotia/internal/plan"
	a, err := loadFlow("../plan", pkg, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := trace{flow: a, partial: map[string]PartialFlow{}}
	for path := range a.files {
		if strings.HasSuffix(filepath.ToSlash(path), "/plan/plan_test.go") {
			if _, _, err := tr.rewrite(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	var first, second Case
	for id, site := range a.sites {
		if site.fn == nil || site.fn.Parent() == nil || site.fn.Parent().Name() != "TestPlan" {
			continue
		}
		flow := a.analyse(id, "")
		key, sources, issues := flow.key, flow.sources, flow.issues
		if len(issues) != 0 {
			t.Errorf("%s: %v", tr.locations[id], issues)
		}
		for _, c := range []*Case{&first, &second} {
			tr.recordFlow(c, tr.locations[id], key, sources, issues)
		}
	}
	if len(first.FlowIDs) == 0 || len(tr.shared) != len(first.FlowIDs) || !slices.Equal(first.FlowIDs, second.FlowIDs) {
		t.Fatalf("missing or repeated planner sources: %d IDs, %d flows", len(first.FlowIDs), len(tr.shared))
	}
	for _, id := range first.FlowIDs {
		flow := tr.shared[id]
		if flow.ID != id || len(flow.Sources) <= inlineSources || flow.Assertion == "" || len(flow.Limits) > 0 || !slices.IsSorted(flow.Sources) {
			t.Errorf("bad shared flow %s", id)
		}
	}
}

func TestOverlapCertificate(t *testing.T) {
	var p Comparison
	for i, obs := range [][]string{{"x", "y"}, {"x", "z"}, {"y", "z"}} {
		p.Cases = append(p.Cases, Case{Name: string(rune('A' + i)), Status: "pass", Functions: []string{"f"}, Outcomes: obs, Checks: []string{"check"}, Assertions: []string{"same"}})
	}
	p.compare()
	for _, c := range p.Cases {
		if c.Class != "overlapping" || len(c.Distinguishes) != 2 || c.CoveredBy != "" {
			t.Errorf("lost combination: %+v", c)
		}
	}
}
