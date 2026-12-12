//go:build go1.27

package explain

import (
	"encoding/json/v2"
	"fmt"
	"go/ast"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ivanvanderbyl/gotia/internal/meta"
)

// A trace shares explain's probe format across all the files of a package.
// Each test case runs in a fresh process, so no goroutine-local test ID is
// needed, even for parallel subtests.
type trace struct {
	dir, exe, out string
	probes        []*probe
	locations     []string
	flow          *flowIndex
	partial       map[string]PartialFlow
	shared        map[string]AssertionFlow
}

func (tr *trace) rewrite(path string) ([]byte, string, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	in := &instrumented{first: len(tr.probes), fset: tr.flow.prog.Fset, src: src, edits: map[int][]edit{}}
	f := tr.flow.files[path]
	if f == nil {
		return nil, "", fmt.Errorf("missing syntax for %s", path)
	}
	test := strings.HasSuffix(path, "_test.go") || tr.flow.deps[path] != ""
	in.file = f
	file := filepath.Base(path)
	if pkg := tr.flow.deps[path]; pkg != "" {
		file = pkg + "/" + file
	}
	if test {
		in.checks(tr.flow)
		for _, p := range in.probes {
			tr.locations = append(tr.locations, fmt.Sprintf("%s:%d", file, p.line))
		}
	} else {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == "init" || fn.Name.Name == "_" {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil {
				r := fn.Recv.List[0].Type
				name = in.text(r.Pos(), r.End()) + "." + name
			}
			start := len(in.probes)
			in.fn = fn
			in.plan()
			for _, p := range in.probes[start:] {
				tr.locations = append(tr.locations, fmt.Sprintf("%s:%d %s", file, p.line, name))
			}
		}
	}
	tr.probes = append(tr.probes, in.probes...)
	return in.source(), f.Name.Name, nil
}

// buildTrace instruments the package once, including checks in both test
// packages. Fail on unsupported probes instead of comparing partial traces.
func buildTrace(tmp string, pkg *meta.Package, flags []string) (*trace, error) {
	flow, err := loadFlow(pkg.Dir, pkg.Path(), flags)
	if err != nil {
		return nil, err
	}
	tr := &trace{partial: map[string]PartialFlow{}, flow: flow, dir: pkg.Dir, exe: filepath.Join(tmp, "cases.test"), out: filepath.Join(tmp, "observations")}
	replace := map[string]string{}
	put := func(name string, data []byte) error {
		dest := filepath.Join(tmp, name)
		replace[filepath.Join(pkg.Dir, name)] = dest
		return os.WriteFile(dest, data, 0600)
	}
	support := map[string]string{pkg.Name: "gotia_redundant_generated_test.go"}
	for _, name := range slices.Concat(pkg.GoFiles, pkg.TestGoFiles, pkg.XTestGoFiles) {
		data, pkgName, err := tr.rewrite(filepath.Join(pkg.Dir, name))
		if err != nil {
			return nil, err
		}
		if pkgName != pkg.Name {
			support[pkgName] = "gotia_redundant_external_test.go"
		}
		if err := put(name, data); err != nil {
			return nil, err
		}
	}
	// Test support libraries in other workspace packages may contain sinks.
	helpers := map[string]string{}
	for _, path := range slices.Sorted(maps.Keys(flow.deps)) {
		before := len(tr.probes)
		data, name, err := tr.rewrite(path)
		if err != nil {
			return nil, err
		}
		if before == len(tr.probes) {
			continue
		}
		dest := filepath.Join(tmp, fmt.Sprintf("helper%d.go", before))
		if err := os.WriteFile(dest, data, 0600); err != nil {
			return nil, err
		}
		replace[path] = dest
		helpers[filepath.Dir(path)] = name
	}
	for dir, name := range helpers {
		path := filepath.Join(dir, "gotia_redundant_helper.go")
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return nil, fmt.Errorf("cannot overlay %s", path)
		}
		dest := filepath.Join(tmp, fmt.Sprintf("support%d.go", len(replace)))
		data := fmt.Appendf(nil, supportSource, name, fieldImports, len(tr.probes)*outcomeSlots)
		if err := os.WriteFile(dest, append(data, fieldSource...), 0600); err != nil {
			return nil, err
		}
		replace[path] = dest
	}
	for pkgName, name := range support {
		// A non-test support file is needed by the ordinary package when an
		// external test imports it. Keep test-only packages test-only.
		if pkgName == pkg.Name && len(pkg.GoFiles) > 0 {
			name = "gotia_redundant_generated.go"
		}
		if _, err := os.Lstat(filepath.Join(pkg.Dir, name)); !os.IsNotExist(err) {
			return nil, fmt.Errorf("cannot overlay %s", name)
		}
		data := fmt.Appendf(nil, supportSource, pkgName, fieldImports, len(tr.probes)*outcomeSlots)
		data = append(data, fieldSource...)
		if err := put(name, data); err != nil {
			return nil, err
		}
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": replace})
	if err != nil {
		return nil, err
	}
	file := filepath.Join(tmp, "overlay.json")
	if err := os.WriteFile(file, overlay, 0600); err != nil {
		return nil, err
	}
	args := slices.Concat([]string{"test", "-c", "-overlay=" + file, "-o", tr.exe}, flags, []string{pkg.Path()})
	cmd := exec.Command("go", args...)
	cmd.Dir = pkg.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("building %s: %w: %s", pkg.Path(), err, lastLines(string(out), 10))
	}
	return tr, nil
}

type mutation struct{ env, description string }

// decode translates process-local probe numbers into source evidence. The
// probe ID distinguishes two conditions or arms on the same line.
func (tr *trace) decode(c *Case, seen map[int]bool, contexts map[int][]string) []mutation {
	var mutations []mutation
	for _, p := range tr.probes {
		hit := func(outcome int) bool { return seen[p.id*outcomeSlots+outcome] }
		if !hit(0) && !hit(1) {
			continue
		}
		loc := tr.locations[p.id]
		key := fmt.Sprintf("%s #%d", loc, p.id)
		switch p.kind {
		case "assert":
			if len(contexts[p.id]) == 0 {
				c.FlowLimits = append(c.FlowLimits, "missing assertion context")
			}
			slices.Sort(contexts[p.id])
			for _, context := range contexts[p.id] {
				flow := tr.flow.analyse(p.id, context)
				issues := flow.issues
				// Flow summaries are cached across cases. Validate their dynamic
				// inputs separately for every execution, including short circuits.
				for _, id := range flow.inputs {
					if id < 0 || !seen[id*outcomeSlots] {
						issues = append(slices.Clone(issues), "unobserved table input")
						break
					}
				}
				c.Assertions = append(c.Assertions, flow.key)
				c.Checks = append(c.Checks, loc+" "+flow.key)
				tr.recordFlow(c, loc, flow.key, flow.sources, issues)
			}
		case kindEntry:
			c.Functions = append(c.Functions, loc)
		case kindArm:
			c.Outcomes = append(c.Outcomes, key+" "+p.label)
		case kindComparison, kindCondition:
			for i, label := range []string{"false", "true", "less", "equal", "greater"} {
				if hit(i) {
					c.Outcomes = append(c.Outcomes, key+" "+p.expr+" "+label)
				}
			}
			// Negating a loop condition can make a terminating loop infinite.
			if !p.loop {
				mutations = append(mutations, mutation{fmt.Sprintf("n%d", p.id), key + " negate " + p.expr})
				if p.kind == kindComparison && hit(outcomeEqual) {
					mutations = append(mutations, mutation{fmt.Sprintf("b%d", p.id), key + " boundary " + p.expr})
				}
			}
		}
	}
	for _, list := range []*[]string{&c.Flows, &c.FlowLimits, &c.Checks, &c.FlowIDs, &c.PartialIDs} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	if len(c.FlowLimits) > 0 {
		c.Status = incompleteFlow
	}
	slices.Sort(c.Assertions)
	c.Assertions = slices.Compact(c.Assertions)
	return mutations
}

// Keep short complete paths inline for readers. Large integration tests
// can otherwise repeat hundreds of the same source strings for each row.
// This only affects presentation. Comparison uses assertion hashes.
const inlineSources = 64

func (tr *trace) recordFlow(c *Case, loc, hash string, sources, issues []string) {
	if len(issues) == 0 && len(sources) <= inlineSources {
		for _, source := range sources {
			c.Flows = append(c.Flows, source+" -> "+loc+" "+hash)
		}
		return
	}
	id := digest(loc, hash, digest(sources...), digest(issues...))
	flow := AssertionFlow{ID: id, Site: loc, Assertion: hash, Sources: sources, Limits: issues}
	if len(issues) > 0 {
		tr.partial[id] = flow
		c.PartialIDs = append(c.PartialIDs, id)
		c.FlowLimits = append(c.FlowLimits, issues...)
		return
	}
	if tr.shared == nil {
		tr.shared = make(map[string]AssertionFlow)
	}
	tr.shared[id] = flow
	c.FlowIDs = append(c.FlowIDs, id)
}
