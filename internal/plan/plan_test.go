//go:build go1.27

package plan_test

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ivanvanderbyl/gotia/internal/changes"
	"github.com/ivanvanderbyl/gotia/internal/plan"
)

// fixture is a module whose tests all pass. Each case below edits a copy of
// it so that particular tests fail.
var fixture = map[string]string{
	"go.mod": `module fix

go 1.27

require (
	example.com/ext v0.0.0
	github.com/stretchr/testify v0.0.0
)

replace example.com/ext => ./third_party/ext

replace github.com/stretchr/testify => ./third_party/testify
`,
	// A stand-in for testify with the same import path and calling
	// convention: Run calls each Test method through t.Run.
	"third_party/testify/go.mod": "module github.com/stretchr/testify\n\ngo 1.27\n",
	"third_party/testify/suite/suite.go": `package suite

import (
	"reflect"
	"strings"
	"testing"
)

type Suite struct{ t *testing.T }

func (s *Suite) T() *testing.T     { return s.t }
func (s *Suite) SetT(t *testing.T) { s.t = t }

type TestingSuite interface {
	T() *testing.T
	SetT(*testing.T)
}

type setupTest interface{ SetupTest() }

func Run(t *testing.T, s TestingSuite) {
	typ := reflect.TypeOf(s)
	for i := range typ.NumMethod() {
		m := typ.Method(i)
		if !strings.HasPrefix(m.Name, "Test") {
			continue
		}
		t.Run(m.Name, func(t *testing.T) {
			s.SetT(t)
			if st, ok := s.(setupTest); ok {
				st.SetupTest()
			}
			m.Func.Call([]reflect.Value{reflect.ValueOf(s)})
		})
	}
}
`,
	"third_party/ext/go.mod":  "module example.com/ext\n\ngo 1.27\n",
	"third_party/ext/ext.go":  "package ext\n\nfunc Tag() string { return \"v1\" }\n\nfunc Apply(f func() int) int { return f() }\n",
	"third_party/ext2/go.mod": "module example.com/ext\n\ngo 1.27\n",
	"third_party/ext2/ext.go": "package ext\n\nfunc Tag() string { return \"v2\" }\n\nfunc Apply(f func() int) int { return f() }\n",

	"fee/fee.go": `package fee

import (
	_ "embed"
	"strconv"
)

const Limit = 10

func Fee() int { return 2 }

func Rate() int { return 5 }

type Price int

func (p Price) String() string { return "p" + strconv.Itoa(int(p)) }

type Charger interface{ Charge() int }

type Flat struct{}

func (Flat) Charge() int { return 7 }

type Tiered struct{}

func (Tiered) Charge() int { return 9 }

var Hook = defaultHook

func defaultHook() int { return 11 }

var Table = build()

func build() int { return 13 }

//go:embed rates.txt
var Rates string

type Doc struct {
	A int ` + "`json:\"a\"`" + `
}
`,
	"fee/rates.txt":         "standard\n",
	"fee/testdata/tier.txt": "gold\n",
	"fee/fee_windows.go":    "package fee\n\nfunc windowsOnly() int { return 1 }\n",
	"fee/internal_test.go":  "package fee\n\nimport \"testing\"\n\nfunc TestHelperValue(t *testing.T) {\n\tif helper() != 1 {\n\t\tt.Fatal(helper())\n\t}\n}\n\nfunc TestHelperTwice(t *testing.T) {\n\tif helper()+helper() != 2 {\n\t\tt.Fatal()\n\t}\n}\n\nfunc helper() int { return 1 }\n",
	"fee/example_test.go":   "package fee_test\n\nimport (\n\t\"fmt\"\n\n\t\"fix/fee\"\n)\n\nfunc ExampleRate() {\n\tfmt.Println(fee.Rate())\n\t// Output: 5\n}\n",
	"fee/fee_test.go": `package fee_test

import (
	"os"
	"testing"

	"fix/fee"
)

func TestFee(t *testing.T) {
	if fee.Fee() != 2 {
		t.Fatal(fee.Fee())
	}
}

func TestRate(t *testing.T) {
	if fee.Rate() != 5 {
		t.Fatal(fee.Rate())
	}
}

func TestTier(t *testing.T) {
	b, err := os.ReadFile("testdata/tier.txt")
	if err != nil || string(b) != "gold\n" {
		t.Fatal(string(b), err)
	}
}
`,
	"checkout/checkout.go": `package checkout

import (
	"encoding/json"
	"fmt"
	"reflect"

	"fix/fee"
)

func Total() int { return fee.Fee() + 1 }

func ViaInterface(c fee.Charger) int { return c.Charge() }

func ViaGeneric[C fee.Charger](c C) int { return c.Charge() }

func ViaReflect(v any) int {
	return int(reflect.ValueOf(v).MethodByName("Charge").Call(nil)[0].Int())
}

func ViaHook() int { return fee.Hook() }

func Label(p fee.Price) string { return fmt.Sprint(p) }

func Start() int { return fee.Table }

func Rates() string { return fee.Rates }

func Within(n int) bool { return n <= fee.Limit }

func Encode() string {
	b, _ := json.Marshal(fee.Doc{A: 1})
	return string(b)
}

func Twice[T any](v T, f func(T) T) T { return f(f(v)) }

func inc(n int) int { return n + 1 }

func Bump() int { return Twice(0, inc) }
`,
	"checkout/checkout_test.go": `package checkout_test

import (
	"testing"

	"fix/checkout"
	"fix/fee"
)

func check[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestTotal(t *testing.T)     { check(t, checkout.Total(), 3) }
func TestFlat(t *testing.T)      { check(t, checkout.ViaInterface(fee.Flat{}), 7) }
func TestTiered(t *testing.T)    { check(t, checkout.ViaInterface(fee.Tiered{}), 9) }
func TestGeneric(t *testing.T)   { check(t, checkout.ViaGeneric(fee.Flat{}), 7) }
func TestReflect(t *testing.T)   { check(t, checkout.ViaReflect(fee.Flat{}), 7) }
func TestHook(t *testing.T)      { check(t, checkout.ViaHook(), 11) }
func TestLabel(t *testing.T)     { check(t, checkout.Label(4), "p4") }
func TestStart(t *testing.T)     { check(t, checkout.Start(), 13) }
func TestRates(t *testing.T)     { check(t, checkout.Rates(), "standard\n") }
func TestWithin(t *testing.T)    { check(t, checkout.Within(10), true) }
func TestEncode(t *testing.T)    { check(t, checkout.Encode(), ` + "`{\"a\":1}`" + `) }
func TestBump(t *testing.T)      { check(t, checkout.Bump(), 2) }
func TestUnrelated(t *testing.T) { check(t, 1+1, 2) }
`,
	"suites/suites_test.go": `package suites

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"fix/checkout"
	"fix/fee"
)

type First struct {
	suite.Suite
	hook int
}

func (s *First) SetupTest() { s.hook = fee.Hook() }

func (s *First) TestRate() {
	if fee.Rate() != 5 {
		s.T().Fatal(fee.Rate())
	}
}

func (s *First) TestTotal() {
	if checkout.Total() != 3 || s.hook != 11 {
		s.T().Fatal(checkout.Total(), s.hook)
	}
}

func TestFirst(t *testing.T) { suite.Run(t, new(First)) }

type Second struct{ suite.Suite }

func (s *Second) TestRate() {
	if fee.Rate() != 5 {
		s.T().Fatal(fee.Rate())
	}
}

func (s *Second) TestTotal() {
	if checkout.Total() != 3 {
		s.T().Fatal(checkout.Total())
	}
}

func TestSecond(t *testing.T) { suite.Run(t, new(Second)) }

// TestIndirect runs a suite through a helper, so the suite type is not
// visible at the suite.Run call.
func TestIndirect(t *testing.T) { runSuite(t, new(Second)) }

func runSuite(t *testing.T, s suite.TestingSuite) { suite.Run(t, s) }
`,
	"banner/banner.go":      "package banner\n\nimport \"example.com/ext\"\n\nfunc Banner() string { return ext.Tag() }\n\nfunc local() int { return 4 }\n\nfunc Applied() int { return ext.Apply(local) }\n",
	"banner/banner_test.go": "package banner\n\nimport \"testing\"\n\nfunc TestBanner(t *testing.T) {\n\tif Banner() != \"v1\" {\n\t\tt.Fatal(Banner())\n\t}\n}\n\nfunc TestApplied(t *testing.T) {\n\tif Applied() != 4 {\n\t\tt.Fatal(Applied())\n\t}\n}\n",
	"state/state.go":        "package state\n\nvar Value int\n",
	"sidefx/sidefx.go":      "package sidefx\n\nimport \"fix/state\"\n\nfunc init() { state.Value = 1 }\n",
	"island/island.go":      "package island\n\nimport \"fix/state\"\n\nfunc Read() int { return state.Value }\n",
	"island/island_test.go": "package island\n\nimport \"testing\"\n\nfunc TestRead(t *testing.T) {\n\tif Read() != 0 {\n\t\tt.Fatal(Read())\n\t}\n}\n",
	"shadow/shadow.go": `package shadow

func min(a, b int) int { return 0 }

func Low() int { return min(3, 4) }

type Base struct{}

func (Base) Name() string { return "base" }

type Derived struct{ Base }

func (Derived) Name() string { return "derived" }

func Who() string { return Derived{}.Name() }
`,
	"shadow/shadow_test.go": "package shadow\n\nimport \"testing\"\n\nfunc TestLow(t *testing.T) {\n\tif Low() != 0 {\n\t\tt.Fatal(Low())\n\t}\n}\n\nfunc TestWho(t *testing.T) {\n\tif Who() != \"derived\" {\n\t\tt.Fatal(Who())\n\t}\n}\n",
	"mainpkg/main_test.go":  "package mainpkg\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nvar ready = false\n\nfunc TestMain(m *testing.M) {\n\tready = true\n\tos.Exit(m.Run())\n}\n\nfunc TestReady(t *testing.T) {\n\tif !ready {\n\t\tt.Fatal()\n\t}\n}\n",
	"mainpkg/doc.go":        "package mainpkg\n",
	"Makefile":              "all:\n",
	"guard/guard.go":        "package guard\n\nimport \"strings\"\n\n// Owner: payments\nfunc Name() string { return strings.ToUpper(\"guard\") }\n",
	// Tests that read the package's source instead of calling it.
	"guard/guard_test.go": `package guard

import (
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

func TestImports(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "guard.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range f.Imports {
		if imp.Path.Value == "\"os\"" {
			t.Fatal("guard must not import os")
		}
	}
}

const sourceFile = "guard.go"

func TestOwner(t *testing.T) {
	src, err := os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "// Owner: payments") {
		t.Fatal("no owner")
	}
}

func TestName(t *testing.T) {
	if Name() != "GUARD" {
		t.Fatal(Name())
	}
}
`,
}

// sourceReaders are the tests of fix/guard that read Go source from disk.
// They run whenever a Go file changes, whatever the change is.
var sourceReaders = []string{"TestImports", "TestOwner"}

const whole = "*"

type selection map[string][]string

func TestPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a fixture module for every case")
	}
	replace := func(file, old, new string) func(map[string]string) {
		return func(files map[string]string) {
			if !strings.Contains(files[file], old) {
				panic(file + " does not contain " + old)
			}
			files[file] = strings.Replace(files[file], old, new, 1)
		}
	}
	set := func(file, content string) func(map[string]string) {
		return func(files map[string]string) { files[file] = content }
	}
	both := func(edits ...func(map[string]string)) func(map[string]string) {
		return func(files map[string]string) {
			for _, e := range edits {
				e(files)
			}
		}
	}
	// Every binary that links fix/fee.
	linksFee := selection{"fix/fee": {whole}, "fix/checkout": {whole}, "fix/suites": {whole}}

	cases := []struct {
		name   string
		edit   func(map[string]string)
		config plan.Config
		full   bool
		want   selection
	}{
		{
			name: "function called directly",
			edit: replace("fee/fee.go", "func Fee() int { return 2 }", "func Fee() int { return 3 }"),
			want: selection{
				"fix/fee":      {"TestFee"},
				"fix/checkout": {"TestTotal"},
				"fix/suites":   {"TestFirst/TestTotal", "TestIndirect", "TestSecond/TestTotal"},
			},
		},
		{
			name: "comments and formatting only",
			edit: replace("fee/fee.go", "func Fee() int { return 2 }", "// Fee is the fee.\nfunc Fee() int {\n\n\treturn 2 // two\n}"),
			want: selection{},
		},
		{
			name: "method reached through an interface, a type parameter and reflection",
			edit: replace("fee/fee.go", "func (Flat) Charge() int { return 7 }", "func (Flat) Charge() int { return 8 }"),
			// TestTiered is the price of not tracking which Charger a call
			// site receives.
			want: selection{"fix/checkout": {"TestFlat", "TestGeneric", "TestReflect", "TestTiered"}},
		},
		{
			name: "function stored in a package variable",
			edit: replace("fee/fee.go", "func defaultHook() int { return 11 }", "func defaultHook() int { return 12 }"),
			want: selection{"fix/checkout": {"TestHook"}, "fix/suites": {"TestFirst"}},
		},
		{
			name: "method called by the standard library on a boxed value",
			edit: replace("fee/fee.go", `return "p" + strconv.Itoa(int(p))`, `return "q" + strconv.Itoa(int(p))`),
			want: selection{"fix/checkout": {"TestLabel"}},
		},
		{
			name: "function run by a package variable initialiser",
			edit: replace("fee/fee.go", "func build() int { return 13 }", "func build() int { return 14 }"),
			want: linksFee,
		},
		{
			name: "embedded file",
			edit: set("fee/rates.txt", "premium\n"),
			want: selection{"fix/checkout": {"TestRates"}},
		},
		{
			name: "file read at run time",
			edit: set("fee/testdata/tier.txt", "silver\n"),
			want: linksFee,
		},
		{
			name: "constant",
			edit: replace("fee/fee.go", "const Limit = 10", "const Limit = 9"),
			want: selection{"fix/checkout": {"TestWithin"}},
		},
		{
			name: "struct tag read by reflection",
			edit: replace("fee/fee.go", `json:"a"`, `json:"b"`),
			want: selection{"fix/checkout": {"TestEncode"}},
		},
		{
			name: "function passed to a generic function",
			edit: replace("checkout/checkout.go", "func inc(n int) int { return n + 1 }", "func inc(n int) int { return n + 2 }"),
			want: selection{"fix/checkout": {"TestBump"}},
		},
		{
			name: "function passed to another module",
			edit: replace("banner/banner.go", "func local() int { return 4 }", "func local() int { return 5 }"),
			want: selection{"fix/banner": {"TestApplied"}},
		},
		{
			name: "one suite method",
			edit: replace("suites/suites_test.go", "func (s *First) TestRate() {\n\tif fee.Rate() != 5 {", "func (s *First) TestRate() {\n\tif fee.Rate() != 6 {"),
			want: selection{"fix/suites": {"TestFirst/TestRate"}},
		},
		{
			name: "suite method of a suite that is also run indirectly",
			edit: replace("suites/suites_test.go", "func (s *Second) TestRate() {\n\tif fee.Rate() != 5 {", "func (s *Second) TestRate() {\n\tif fee.Rate() != 6 {"),
			want: selection{"fix/suites": {"TestIndirect", "TestSecond/TestRate"}},
		},
		{
			name: "suite set-up method",
			edit: replace("suites/suites_test.go", "s.hook = fee.Hook()", "s.hook = fee.Hook() + 1"),
			want: selection{"fix/suites": {"TestFirst"}},
		},
		{
			name: "suite method added",
			edit: replace("suites/suites_test.go", "func TestFirst(", "func (s *First) TestNew() { s.T().Fatal(\"new\") }\n\nfunc TestFirst("),
			want: selection{"fix/suites": {"TestFirst/TestNew"}},
		},
		{
			name: "test function",
			edit: replace("fee/fee_test.go", "if fee.Rate() != 5 {", "if fee.Rate() != 6 {"),
			want: selection{"fix/fee": {"TestRate"}},
		},
		{
			name: "helper in a test file",
			edit: replace("fee/internal_test.go", "func helper() int { return 1 }", "func helper() int { return 2 }"),
			want: selection{"fix/fee": {"TestHelperTwice", "TestHelperValue"}},
		},
		{
			name: "expected output of an example",
			edit: replace("fee/example_test.go", "// Output: 5", "// Output: 6"),
			want: selection{"fix/fee": {"ExampleRate"}},
		},
		{
			name: "TestMain",
			edit: replace("mainpkg/main_test.go", "ready = true", "ready = false"),
			want: selection{"fix/mainpkg": {whole}},
		},
		{
			name: "dependency replaced",
			edit: replace("go.mod", "example.com/ext => ./third_party/ext", "example.com/ext => ./third_party/ext2"),
			want: selection{"fix/banner": {whole}},
		},
		{
			name: "import that adds start-up code",
			edit: replace("island/island.go", `import "fix/state"`, "import (\n\t\"fix/state\"\n\n\t_ \"fix/sidefx\"\n)"),
			want: selection{"fix/island": {whole}},
		},
		{
			name: "declaration removed that hid a predeclared function",
			edit: replace("shadow/shadow.go", "func min(a, b int) int { return 0 }\n", ""),
			want: selection{"fix/shadow": {"TestLow"}},
		},
		{
			name: "method removed that hid a promoted method",
			edit: replace("shadow/shadow.go", "func (Derived) Name() string { return \"derived\" }\n", ""),
			want: selection{"fix/shadow": {"TestWho"}},
		},
		{
			name: "file excluded by build constraints",
			edit: replace("fee/fee_windows.go", "return 1", "return 2"),
			want: selection{},
		},
		{
			name: "package added",
			edit: both(set("fresh/fresh.go", "package fresh\n\nfunc One() int { return 2 }\n"),
				set("fresh/fresh_test.go", "package fresh\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal(One())\n\t}\n}\n")),
			want: selection{"fix/fresh": {whole}},
		},
		{
			name: "file outside every package",
			edit: set("Makefile", "all: test\n"),
			full: true,
		},
		{
			name:   "file outside every package, ignored by config",
			edit:   set("Makefile", "all: test\n"),
			config: plan.Config{Ignore: []string{"/Makefile"}},
			want:   selection{},
		},
		{
			name:   "file outside every package, mapped by config",
			edit:   set("Makefile", "all: test\n"),
			config: plan.Config{Map: []plan.MapRule{{Paths: []string{"Makefile"}, Packages: []string{"fix/island"}}}},
			want:   selection{"fix/island": {whole}},
		},
		{
			name: "files ignored by default",
			edit: both(
				set("fee/CLAUDE.md", "Notes for coding agents.\n"),
				set("AGENTS.md", "Notes for coding agents.\n"),
				set(".agents/skills/review/SKILL.md", "How to review.\n"),
				set(".gotia.json", "{}\n"),
				set(".gitattributes", "* text=auto\n")),
			want: selection{},
		},
		{
			name:   "map rule on a file ignored by default",
			edit:   set("fee/CLAUDE.md", "Notes for coding agents.\n"),
			config: plan.Config{Map: []plan.MapRule{{Paths: []string{"CLAUDE.md"}, Packages: []string{"fix/island"}}}},
			want:   selection{"fix/island": {whole}},
		},
		{
			name:   "full rule on a file ignored by default",
			edit:   set("AGENTS.md", "Notes for coding agents.\n"),
			config: plan.Config{Full: []string{"AGENTS.md"}},
			full:   true,
		},
		{
			name:   "file matching a full rule",
			edit:   replace("fee/fee.go", "func Fee() int { return 2 }", "func Fee() int { return 3 }"),
			config: plan.Config{Full: []string{"fee/"}},
			full:   true,
		},
		{
			name: "import that a test finds by parsing the source",
			edit: replace("guard/guard.go", "import \"strings\"\n", "import (\n\t\"os\"\n\t\"strings\"\n)\n\nfunc Env() string { return os.Getenv(\"GUARD\") }\n"),
			want: selection{"fix/guard": sourceReaders},
		},
		{
			name: "comment that a test reads",
			edit: replace("guard/guard.go", "// Owner: payments", "// Owner: nobody"),
			want: selection{"fix/guard": sourceReaders},
		},
		{
			name:   "map rule on a Go file adds to the analysis of its declarations",
			edit:   replace("fee/fee.go", "func Fee() int { return 2 }", "func Fee() int { return 3 }"),
			config: plan.Config{Map: []plan.MapRule{{Paths: []string{"fee/fee.go"}, Packages: []string{"fix/island"}}}},
			want: selection{
				"fix/fee":      {"TestFee"},
				"fix/checkout": {"TestTotal"},
				"fix/suites":   {"TestFirst/TestTotal", "TestIndirect", "TestSecond/TestTotal"},
				"fix/island":   {whole},
			},
		},
		{
			name:   "ignore rule does not hide compiled Go source",
			edit:   replace("fee/fee.go", "func Fee() int { return 2 }", "func Fee() int { return 3 }"),
			config: plan.Config{Ignore: []string{"fee/"}},
			want: selection{
				"fix/fee":      {"TestFee"},
				"fix/checkout": {"TestTotal"},
				"fix/suites":   {"TestFirst/TestTotal", "TestIndirect", "TestSecond/TestTotal"},
			},
		},
		{
			name: "go version",
			edit: replace("go.mod", "module fix\n\ngo 1.27\n", "module fix\n\ngo 1.27.1\n"),
			full: true,
		},
	}

	base := t.TempDir()
	write(t, base, fixture)
	if out, err := goTest(base, "./..."); err != nil {
		t.Fatalf("the fixture's own tests fail: %v\n%s", err, out)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := maps.Clone(fixture)
			tc.edit(files)
			head := t.TempDir()
			write(t, head, files)

			p, err := plan.Build(plan.Options{Source: &changes.Dirs{Base: base, Head: head}, Config: &tc.config})
			if err != nil {
				t.Fatal(err)
			}
			if (p.Full != nil) != tc.full {
				t.Fatalf("full suite = %+v, want %v", p.Full, tc.full)
			}
			got := selection{}
			for _, pkg := range p.Packages {
				if pkg.Whole {
					got[pkg.Package] = []string{whole}
					continue
				}
				for _, test := range pkg.Tests {
					got[pkg.Package] = append(got[pkg.Package], test.Name)
				}
			}
			if _, named := tc.want["fix/guard"]; !named && slices.Equal(got["fix/guard"], sourceReaders) {
				// Expected of every change to a Go file; the cases that
				// name fix/guard check it.
				delete(got, "fix/guard")
			}
			if !tc.full && !maps.EqualFunc(got, tc.want, slices.Equal[[]string]) {
				t.Errorf("selected %v\nwant     %v\n%s", got, tc.want, reasons(p))
			}

			// What really fails comes from running everything.
			failed := failures(t, head, "./...")
			for _, f := range failed {
				if !tc.full && !covers(got, f) {
					t.Errorf("the plan leaves out %s, which fails", f)
				}
			}
			// The printed lines must run what the plan selected.
			var ran []string
			for _, perPackage := range []bool{false, true} {
				ran = nil
				for _, line := range p.Lines(perPackage) {
					ran = append(ran, failures(t, head, strings.Fields(line)...)...)
				}
				slices.Sort(ran)
				if !slices.Equal(ran, failed) {
					t.Errorf("per-package=%v: running %q fails %v, the full suite fails %v", perPackage, p.Lines(perPackage), ran, failed)
				}
			}
			// So must two shards that are given the candidates between them.
			var candidates []string
			if p.Full != nil {
				out, err := exec.Command("go", "-C", head, "list", "./...").Output()
				if err != nil {
					t.Fatal(err)
				}
				candidates = strings.Fields(string(out))
			}
			for _, pkg := range p.Packages {
				candidates = append(candidates, pkg.Package)
			}
			var shards [2][]string
			for i, pkg := range candidates {
				shards[i%2] = append(shards[i%2], pkg)
			}
			ran = nil
			for _, shard := range shards {
				for _, line := range p.Shard(shard).Lines(false) {
					ran = append(ran, failures(t, head, strings.Fields(line)...)...)
				}
			}
			slices.Sort(ran)
			if !slices.Equal(ran, failed) {
				t.Errorf("shards %q fail %v, the full suite fails %v", shards, ran, failed)
			}
		})
	}
}

func reasons(p *plan.Plan) string {
	var sb strings.Builder
	for _, pkg := range p.Packages {
		if pkg.Whole {
			sb.WriteString(pkg.Package + ": " + pkg.Reason + "\n")
		}
		for _, test := range pkg.Tests {
			sb.WriteString(pkg.Package + " " + test.Name + ": " + strings.Join(test.Why, " -> ") + "\n")
		}
	}
	return sb.String()
}

// covers reports whether a selection runs the failing test "pkg Test/Sub".
func covers(sel selection, failure string) bool {
	pkg, test, _ := strings.Cut(failure, " ")
	for _, name := range sel[pkg] {
		if name == whole || name == test || strings.HasPrefix(test, name+"/") || strings.HasPrefix(name, test+"/") {
			return true
		}
	}
	return false
}

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func goTest(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", append([]string{"test", "-count=1", "-json"}, args...)...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

// failures runs go test and returns the failing tests as "pkg Test/Sub",
// keeping only the innermost failing name of each chain, plus "pkg" for a
// package that failed without a failing test.
func failures(t *testing.T, dir string, args ...string) []string {
	t.Helper()
	out, _ := goTest(dir, args...)
	failed := map[string]bool{}
	pkgFailed := map[string]bool{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var ev struct{ Action, Package, Test string }
		if err := dec.Decode(&ev); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("go test %v: %v\n%s", args, err, out)
		}
		if ev.Action != "fail" {
			continue
		}
		if ev.Test == "" {
			pkgFailed[ev.Package] = true
		} else {
			failed[ev.Package+" "+ev.Test] = true
		}
	}
	var list []string
	for f := range failed {
		pkg, _, _ := strings.Cut(f, " ")
		delete(pkgFailed, pkg)
		inner := true
		for other := range failed {
			if strings.HasPrefix(other, f+"/") {
				inner = false
			}
		}
		if inner {
			list = append(list, f)
		}
	}
	for pkg := range pkgFailed {
		list = append(list, pkg)
	}
	slices.Sort(list)
	return list
}
