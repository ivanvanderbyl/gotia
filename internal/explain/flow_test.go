//go:build go1.27

package explain

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestInterprocedural(t *testing.T) {
	dir := module(t, map[string]string{
		"price.go": `package shop
import "shop/model"
type Quote struct{Total,Tax int}
func Price(n int)Quote{return Quote{model.Compute(n),model.Compute(n)}}
func Pair(n int)(int,int){return n,n}
func Copy(p *int,n int){*p=n}
func Alias(p *int)*int{return p}
type Holder struct{P *int}
type Source interface{Amount()int}
func(q Quote)Amount()int{return q.Total}
func Read(s Source)int{return s.Amount()}
func Apply(fn func(int)int,n int)int{return fn(n)}
func Recur(n int)int{if n<=0{return 2};return Recur(n-1)}
`,
		"helper_test.go": `package shop
import ("testing"; "shop/check")
func verify(t *testing.T, actual int){t.Helper(); check.Same(t,actual,2)}
func project(q Quote)int{return q.Total}
func identity[T any](x T)T{return x}
func get(n int)int{return Price(n).Total}
`,
		"price_test.go": `package shop
import "testing"
func TestA(t *testing.T){q:=Price(2);verify(t,q.Total)}
func TestB(t *testing.T){q:=Price(2);verify(t,q.Tax)}
func TestC(t *testing.T){verify(t,project(Price(2)))}
func TestD(t *testing.T){x:=3;x=get(2);verify(t,x)}
func TestE(t *testing.T){verify(t,identity(Price(2).Total))}
func TestF(t *testing.T){verify(t,Price(3).Total)}
func TestDirect(t *testing.T){if Price(2).Total!=2{t.Fail()}}
func TestLeft(t *testing.T){a,_:=Pair(2);verify(t,a)}
func TestRight(t *testing.T){_,b:=Pair(2);verify(t,b)}
func TestAlias(t *testing.T){var x int;p:=&x;Copy(p,Price(2).Total);verify(t,x)}
func TestAliasTax(t *testing.T){var x int;Copy(&x,Price(2).Tax);verify(t,x)}
func TestReturn(t *testing.T){var x int;*Alias(&x)=Price(2).Total;verify(t,x)}
func TestReturnTax(t *testing.T){var x int;*Alias(&x)=Price(2).Tax;verify(t,x)}
func TestStored(t *testing.T){var x int;h:=Holder{&x};*h.P=Price(2).Total;verify(t,x)}
func TestStoredTax(t *testing.T){var x int;h:=Holder{&x};*h.P=Price(2).Tax;verify(t,x)}
func TestMethod(t *testing.T){verify(t,Read(Price(2)))}
func TestCallback(t *testing.T){verify(t,Apply(get,2))}
func TestRecursive(t *testing.T){verify(t,Recur(3))}
func TestClosure(t *testing.T){q:=Price(2);f:=func()int{return q.Total};verify(t,f())}
func TestBranch(t *testing.T){q:=Price(2);n:=q.Total;if q.Tax>2{n=q.Tax};verify(t,n)}
func TestTable(t *testing.T){
 for _,tc:=range []struct{name string;n int}{{"a",2},{"b",3},{"c",2}}{
 t.Run(tc.name,func(t *testing.T){verify(t,get(tc.n))})
 }
}
`,
	})
	for path, src := range map[string]string{
		"check": `package check
import "testing"
func Same(t *testing.T,got,want int){t.Helper();if got!=want{t.Fatal(got)}}`,
		"model": `package model
func Compute(n int)int{if n>3{return n};return 2}`,
	} {
		if err := os.Mkdir(filepath.Join(dir, path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path, "lib.go"), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func() *Redundancy {
		r, err := Redundant(RedundantOptions{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := run()
	cases := map[string]Case{}
	for _, c := range r.Packages[0].Cases {
		cases[c.Name] = c
		if c.Name == "TestRecursive" {
			if c.Status != "pass" || len(c.FlowLimits) > 0 || !strings.Contains(strings.Join(c.Flows, " "), "shop.Recur result[0] (recursive)") {
				t.Errorf("recursion %+v", c)
			}
			continue
		}
		if c.Status != "pass" || len(c.Assertions) != 1 || len(c.Flows) == 0 {
			t.Errorf("missing evidence %+v", c)
		}
		if !strings.HasPrefix(c.Name, "TestLeft") && c.Name != "TestRight" && !strings.Contains(strings.Join(c.Flows, " "), "shop/model.Compute") {
			t.Errorf("lost transitive flow %+v", c)
		}
	}
	if len(cases) != 23 {
		t.Errorf("got %d cases", len(cases))
	}
	for _, pair := range [][2]string{{"TestA", "TestC"}, {"TestA", "TestD"}, {"TestA", "TestE"}, {"TestA", "TestDirect"}, {"TestTable/a", "TestTable/c"}} {
		a, b := cases[pair[0]], cases[pair[1]]
		if !reflect.DeepEqual(a.Assertions, b.Assertions) || !reflect.DeepEqual(a.Fields, b.Fields) {
			t.Errorf("want equivalent: %+v vs %+v", a, b)
		}
	}
	for _, pair := range [][2]string{
		{"TestA", "TestB"}, {"TestA", "TestF"}, {"TestLeft", "TestRight"}, {"TestAlias", "TestAliasTax"},
		{"TestReturn", "TestReturnTax"}, {"TestStored", "TestStoredTax"}, {"TestTable/a", "TestTable/b"}, {"TestBranch", "TestA"},
	} {
		a, b := cases[pair[0]], cases[pair[1]]
		if reflect.DeepEqual(a.Assertions, b.Assertions) && reflect.DeepEqual(a.Fields, b.Fields) {
			t.Errorf("want distinct: %+v vs %+v", a, b)
		}
	}
	if !reflect.DeepEqual(r, run()) {
		t.Error("unstable flow report")
	}
}

func TestFlowLimits(t *testing.T) {
	dir := module(t, map[string]string{
		"shop.go": `package shop
var State int
func Global()int{return State}
func Length(in string)int{return len(in)}
func Inc(n int)int{return n+1}
func Run(fn func(int)int,n int)int{return fn(n)}
`,
		"shop_test.go": `package shop_test
import("testing";"shop")
func check(t *testing.T,n int){if n!=2{t.Fail()}}
func TestAmbiguous(t *testing.T){check(t,shop.Inc(1));check(t,shop.Inc(1))}
func TestGlobal(t *testing.T){if shop.Global()!=0{t.Fail()}}
func TestDispatch(t *testing.T){fn:=shop.Inc;if shop.Global()>0{fn=func(n int)int{return n}};check(t,shop.Run(fn,1))}
func TestLongA(t *testing.T){if shop.Length("123456789012345678901234567890AAAAAAAAAAAAAA")==0{t.Fail()}}
func TestLongB(t *testing.T){if shop.Length("123456789012345678901234567890BBBBBBBBBBBBBB")==0{t.Fail()}}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	if len(p.Cases) != 5 || len(p.Cover) > 0 {
		t.Fatalf("unexpected report %+v", p)
	}
	for _, c := range p.Cases {
		if strings.HasPrefix(c.Name, "TestLong") {
			if c.Class != "unique" {
				t.Errorf("lost constant suffix: %+v", c)
			}
			continue
		}
		// The helper bindings and global remain unresolved. The reached
		// calls and comparisons, however, differ from every peer.
		if c.Class != "distinct" || len(c.Distinguishes) == 0 || c.Status != incompleteFlow || len(c.FlowLimits) == 0 || c.CoveredBy != "" {
			t.Errorf("expected incomplete flow %+v", c)
		}
	}
}

func TestFlowThroughLibraryAndClosure(t *testing.T) {
	dir := module(t, map[string]string{
		"calc.go": `package shop
import("encoding/json"; "strings")
func Decode(data string) int {
 var result int
 if err:=json.Unmarshal([]byte(data),&result);err!=nil{return -1}
 return result
}
func Sum(s string)int{
 n:=0
 add:=func(x string){n+=len(x)}
 for x:=range strings.SplitSeq(s,","){add(x)}
 return n
}`,
		"calc_test.go": `package shop
import("testing"; "slices")
func TestA(t *testing.T){if !slices.Equal([]int{Decode("2")},[]int{2}){t.Fail()}}
func TestB(t *testing.T){if !slices.Equal([]int{Decode(" 2")},[]int{2}){t.Fail()}}
func TestC(t *testing.T){if Sum("a,b")!=2{t.Fail()}}
func TestD(t *testing.T){if Sum("b,a")!=2{t.Fail()}}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Packages[0]
	if len(p.Cases) != 4 {
		t.Fatal(p)
	}
	for _, c := range p.Cases {
		if c.Class != "unique" {
			t.Errorf("lost input through library or closure: %+v", c)
		}
	}
}
