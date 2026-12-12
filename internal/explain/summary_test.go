//go:build go1.27

package explain

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestReusableSummaries(t *testing.T) {
	// Expanding both branches independently visits over 65,000 leaf
	// applications. Only one (function, input) pair per level is needed.
	code := "package shop\nfunc level0(n int)int{return n+1}\n"
	for i := 1; i <= 16; i++ {
		code += fmt.Sprintf("func level%d(n int)int{return level%d(n)+level%d(n)}\n", i, i-1, i-1)
	}
	dir := module(t, map[string]string{
		"sum.go": code + `
var State int
func Pair(n,unused int)(int,int){return level16(n),unused}
func Both(x,y int)int{return level16(x)-level16(y)}
func Read(x int)int{return x+State}
`,
		"sum_test.go": `package shop
import "testing"
func TestA(t *testing.T){n,_:=Pair(1,State);if n<=0{t.Fail()}}
func TestB(t *testing.T){n,_:=Pair(1,2);if n<=0{t.Fail()}}
func TestC(t *testing.T){n,_:=Pair(2,2);if n<=0{t.Fail()}}
func TestSlot(t *testing.T){_,n:=Pair(1,2);if n<=0{t.Fail()}}
func TestState(t *testing.T){_,n:=Pair(1,State);if n!=0{t.Fail()}}
func TestMutable(t *testing.T){if Read(1)!=1{t.Fail()}}
func TestOrderA(t *testing.T){if Both(1,2)==0{t.Fail()}}
func TestOrderB(t *testing.T){if Both(2,1)==0{t.Fail()}}
`,
	})
	r, err := Redundant(RedundantOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]Case{}
	for _, c := range r.Packages[0].Cases {
		cases[c.Name] = c
		if c.Name == "TestMutable" || c.Name == "TestState" {
			if c.Status != incompleteFlow || c.CoveredBy != "" || !strings.Contains(strings.Join(c.FlowLimits, " "), "mutable global") {
				t.Errorf("lost state %+v", c)
			}
		} else if c.Status != "pass" || len(c.Assertions) != 1 {
			t.Errorf("incomplete %+v", c)
		}
	}
	if len(cases) != 8 || cases["TestB"].CoveredBy != "TestA" {
		t.Fatalf("unused argument changed result %+v", cases["TestB"])
	}
	if !strings.Contains(strings.Join(cases["TestA"].Flows, " "), "shop.level0 result[0]") {
		t.Fatal("lost leaf source")
	}
	for _, pair := range [][2]string{{"TestA", "TestC"}, {"TestA", "TestSlot"}, {"TestOrderA", "TestOrderB"}} {
		if slices.Equal(cases[pair[0]].Assertions, cases[pair[1]].Assertions) {
			t.Errorf("conflated %v", pair)
		}
	}
}

func TestChannelAndLibraryEffects(t *testing.T) {
	dir := module(t, map[string]string{
		"model.go": `package shop
import("encoding/json/v2";"encoding/json/jsontext";"go/scanner";"go/token";"slices";"strings")
func send(ch chan<- int,n int){ch<-n+1}
func Async(n int)int{ch:=make(chan int);go send(ch,n);return <-ch}
func Local(n int)int{ch:=make(chan int,1);ch<-n;return <-ch}
func Multiple(n int)int{ch:=make(chan int,2);ch<-n;ch<-1;return <-ch}
func Closed(n int)int{ch:=make(chan int,1);ch<-n;close(ch);return <-ch}
func First(x int)int{nums:=[]int{x,2};slices.Sort(nums);return nums[0]}
func Decode(in string)int{d:=jsontext.NewDecoder(strings.NewReader(in));var n int;_ = json.UnmarshalDecode(d,&n);return n}
func Diagnostic(in string)string{
 var sc scanner.Scanner
 f:=token.NewFileSet().AddFile("",-1,len(in))
 var msg string
 sc.Init(f,[]byte(in),func(p token.Position,problem string){msg=problem},0)
 sc.Scan()
 return msg
}
func Scan(in string)string{var sc scanner.Scanner;f:=token.NewFileSet().AddFile("",-1,len(in));sc.Init(f,[]byte(in),nil,0);_,_,lit:=sc.Scan();return lit}
`,
		"model_test.go": `package shop
import "testing"
func TestAsyncA(t *testing.T){if Async(1)<=0{t.Fail()}}
func TestAsyncB(t *testing.T){if Async(2)<=0{t.Fail()}}
func TestLocalA(t *testing.T){if Local(1)<=0{t.Fail()}}
func TestLocalB(t *testing.T){if Local(2)<=0{t.Fail()}}
func TestMultiple(t *testing.T){if Multiple(1)<=0{t.Fail()}}
func TestClosed(t *testing.T){if Closed(1)<=0{t.Fail()}}
func TestFirstA(t *testing.T){if First(3)!=2{t.Fail()}}
func TestFirstB(t *testing.T){if First(4)!=2{t.Fail()}}
func TestDecodeA(t *testing.T){if Decode("1")<=0{t.Fail()}}
func TestDecodeB(t *testing.T){if Decode("2")<=0{t.Fail()}}
func TestDiagnosticA(t *testing.T){if Diagnostic("0x")==""{t.Fail()}}
func TestDiagnosticB(t *testing.T){if Diagnostic("0b")==""{t.Fail()}}
func TestScanA(t *testing.T){if len(Scan("one"))!=3{t.Fail()}}
func TestScanB(t *testing.T){if len(Scan("two"))!=3{t.Fail()}}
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
	cases := map[string]Case{}
	for _, c := range r.Packages[0].Cases {
		cases[c.Name] = c
		if c.Name == "TestMultiple" || c.Name == "TestClosed" {
			if !slices.Contains(c.FlowLimits, "channel receive") || c.CoveredBy != "" {
				t.Errorf("unsafe channel %+v", c)
			}
		} else if c.Status != "pass" || c.Class != "unique" {
			t.Errorf("lost dependency %+v", c)
		}
	}
	if len(cases) != 14 || len(r.Packages[0].Cover) > 0 {
		t.Fatalf("unexpected cases %d", len(cases))
	}
	for _, name := range []string{"Async", "Local", "First", "Decode", "Diagnostic", "Scan"} {
		if slices.Equal(cases["Test"+name+"A"].Assertions, cases["Test"+name+"B"].Assertions) {
			t.Errorf("lost %s input", name)
		}
	}
	if !reflect.DeepEqual(r, run()) {
		t.Error("non-deterministic effect report")
	}
}

func TestTempDirEvidence(t *testing.T) {
	dir := module(t, map[string]string{
		"names.go": `package shop
func Nonempty(s string)bool{return s!=""}
`,
		"names_test.go": `package shop
import("testing";"path/filepath")
type fixed string
func(f fixed) TempDir()string{return string(f)}
func TestPaths(t *testing.T){
 root:=t.TempDir()
 real,err:=filepath.EvalSymlinks(root)
 if err!=nil{t.Fatal(err)}
 other:=t.TempDir()
 for _,tc:=range []struct{name,path string}{
 {"first",filepath.Join(root,"x")},{"same",filepath.Join(real,"x")},{"other",filepath.Join(other,"x")},{"file",filepath.Join(real,"y")},
 {"fixed-a",fixed("one").TempDir()},{"fixed-b",fixed("two").TempDir()},
 }{
 t.Run(tc.name,func(t *testing.T){if !Nonempty(tc.path){t.Fail()}})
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
	a, b := run(), run()
	if !reflect.DeepEqual(a, b) {
		t.Error("temporary directory leaked into fingerprints")
	}
	if len(a.Packages[0].Cases) != 6 {
		t.Fatal("missing rows")
	}
	for _, c := range a.Packages[0].Cases {
		want := "unique"
		switch c.Name {
		case "TestPaths/first":
			want = "representative"
		case "TestPaths/same":
			want = "duplicate"
		}
		if c.Class != want {
			t.Errorf("%+v, want %s", c, want)
		}
	}
}
