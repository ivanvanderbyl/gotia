//go:build go1.27

// Package impact answers one question over the facts of a workspace: which
// declarations depend, directly or transitively, on a set of changed ones.
package impact

import (
	"slices"
	"strings"
	"sync"

	"github.com/ivanvanderbyl/gotia/internal/facts"
)

// Graph holds the dependency edges of a workspace, reversed, so that a walk
// from a changed node visits everything that depends on it.
type Graph struct {
	ids  map[string]uint32
	keys []string
	// The nodes with an edge to n are deps[start[n]:start[n+1]].
	start []uint32
	deps  []uint32
	// suites maps a suite node to the Test methods of that suite type.
	// These edges are kept out of deps so that a changed Test method does
	// not by itself select every runner of the suite. See Reach.Suites.
	suites map[uint32][]uint32

	// pkg is the package each node belongs to, as an index into pkgIDs, or
	// 0 for a node that belongs to none, such as an interface method call.
	pkg    []uint32
	pkgIDs map[string]uint32
	// test marks nodes declared in _test.go files, which are only linked
	// into the test binary of their own package.
	test []bool

	fwdOnce  sync.Once
	fwdStart []uint32
	fwd      []uint32
}

type edge struct{ from, to uint32 }

// New builds the graph from the facts of every workspace package.
func New(pkgs map[string]*facts.Package) *Graph {
	g := &Graph{ids: map[string]uint32{}, suites: map[uint32][]uint32{}, pkgIDs: map[string]uint32{"": 0}}
	paths := make([]string, 0, len(pkgs))
	for path := range pkgs {
		paths = append(paths, path)
	}
	slices.Sort(paths)

	type target struct {
		sig  string
		node uint32
	}
	methods := map[string][]target{}
	testNodes := map[uint32]bool{}
	var edges []edge
	for _, path := range paths {
		p := pkgs[path]
		local := make([]uint32, len(p.Strings))
		for i, s := range p.Strings {
			local[i] = g.id(s)
		}
		testTypes := map[string]bool{}
		for _, d := range p.Decls {
			from := g.id(facts.DeclNode(p.Path, d.Key))
			if d.Test {
				testNodes[from] = true
				if d.Kind == 't' {
					testTypes[d.Key] = true
				}
			}
			for _, r := range d.Refs {
				edges = append(edges, edge{from, local[r]})
			}
		}
		for _, b := range p.Boxes {
			from := g.id(facts.BoxPrefix + facts.DeclNode(p.Path, b.Type))
			if testTypes[b.Type] {
				testNodes[from] = true
			}
			for _, r := range b.Refs {
				edges = append(edges, edge{from, local[r]})
			}
		}
		for _, st := range p.SuiteTypes {
			suite := g.id(facts.SuitePrefix + facts.DeclNode(p.Path, st.Type))
			if testTypes[st.Type] {
				testNodes[suite] = true
			}
			for _, key := range st.Methods {
				g.suites[suite] = append(g.suites[suite], g.id(facts.DeclNode(p.Path, key)))
			}
		}
		for _, m := range p.Methods {
			shape, sig := facts.SplitDispatchKey(m.Shape)
			methods[shape] = append(methods[shape], target{sig, g.id(facts.DeclNode(p.Path, m.Key))})
		}
	}

	// An interface method reaches every concrete method of the same name
	// and arity whose signature is identical, or cannot be compared.
	for n := 0; n < len(g.keys); n++ {
		key := g.keys[n]
		if !strings.HasPrefix(key, facts.DispatchPrefix) {
			continue
		}
		shape, sig := facts.SplitDispatchKey(key)
		for _, t := range methods[shape] {
			if sig == "" || t.sig == "" || sig == t.sig {
				edges = append(edges, edge{uint32(n), t.node})
			}
		}
	}

	g.pkg = make([]uint32, len(g.keys))
	g.test = make([]bool, len(g.keys))
	for n, key := range g.keys {
		g.test[n] = testNodes[uint32(n)]
		if strings.HasPrefix(key, facts.DispatchPrefix) || key == facts.SourceNode {
			continue
		}
		key = strings.TrimPrefix(strings.TrimPrefix(key, facts.BoxPrefix), facts.SuitePrefix)
		path, _, _ := strings.Cut(key, "#")
		id, ok := g.pkgIDs[path]
		if !ok {
			id = uint32(len(g.pkgIDs))
			g.pkgIDs[path] = id
		}
		g.pkg[n] = id
	}

	g.start = make([]uint32, len(g.keys)+1)
	for _, e := range edges {
		g.start[e.to+1]++
	}
	for i := 1; i < len(g.start); i++ {
		g.start[i] += g.start[i-1]
	}
	g.deps = make([]uint32, len(edges))
	fill := slices.Clone(g.start[:len(g.keys)])
	for _, e := range edges {
		g.deps[fill[e.to]] = e.from
		fill[e.to]++
	}
	return g
}

func (g *Graph) id(key string) uint32 {
	if i, ok := g.ids[key]; ok {
		return i
	}
	i := uint32(len(g.keys))
	g.ids[key] = i
	g.keys = append(g.keys, key)
	return i
}

// Len returns the number of nodes and edges.
func (g *Graph) Len() (nodes, edges int) { return len(g.keys), len(g.deps) }

// Scope is the part of the graph that one test binary links. A chain of
// references that leaves it cannot happen in that binary.
type Scope struct {
	// allow is indexed like Graph.pkgIDs: 0 for a package that is not
	// linked, 1 for one linked without its test files, 2 for one linked
	// with them.
	allow []uint8
}

// Scope returns the scope of a binary that links the given packages, and
// the test files of the packages in withTests.
func (g *Graph) Scope(linked []string, withTests ...string) *Scope {
	s := &Scope{allow: make([]uint8, len(g.pkgIDs))}
	s.allow[0] = 2
	for _, p := range linked {
		if id, ok := g.pkgIDs[p]; ok {
			s.allow[id] = 1
		}
	}
	for _, p := range withTests {
		if id, ok := g.pkgIDs[p]; ok {
			s.allow[id] = 2
		}
	}
	return s
}

func (g *Graph) allowed(s *Scope, n uint32) bool {
	if s == nil {
		return true
	}
	a := s.allow[g.pkg[n]]
	return a == 2 || (a == 1 && !g.test[n])
}

const unvisited = ^uint32(0)

// Reach is the set of nodes that depend on some seed.
type Reach struct {
	g     *Graph
	scope *Scope
	// via[n] is the node through which n was first reached, n itself for a
	// seed, or unvisited.
	via   []uint32
	count int
}

// Dependents walks from the seeds to everything that depends on them
// without leaving the scope. A nil scope is the whole graph. Seeds that are
// not in the graph are ignored: nothing refers to them.
func (g *Graph) Dependents(seeds []string, scope *Scope) *Reach {
	r := &Reach{g: g, scope: scope}
	var queue []uint32
	for _, s := range seeds {
		n, ok := g.ids[s]
		if !ok || !g.allowed(scope, n) {
			continue
		}
		if r.via == nil {
			r.via = make([]uint32, len(g.keys))
			for i := range r.via {
				r.via[i] = unvisited
			}
		}
		if r.via[n] == unvisited {
			r.via[n] = n
			queue = append(queue, n)
		}
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		r.count++
		for _, d := range g.deps[g.start[n]:g.start[n+1]] {
			if r.via[d] == unvisited && g.allowed(scope, d) {
				r.via[d] = n
				queue = append(queue, d)
			}
		}
	}
	return r
}

// Has reports whether key depends on a seed.
func (r *Reach) Has(key string) bool {
	if r.via == nil {
		return false
	}
	n, ok := r.g.ids[key]
	return ok && r.via[n] != unvisited
}

// Count returns the number of nodes reached.
func (r *Reach) Count() int { return r.count }

// Path returns the chain of nodes from key down to the seed it depends on,
// or nil when key was not reached.
func (r *Reach) Path(key string) []string {
	if r.via == nil {
		return nil
	}
	n, ok := r.g.ids[key]
	if !ok || r.via[n] == unvisited {
		return nil
	}
	var out []string
	for {
		out = append(out, r.g.keys[n])
		next := r.via[n]
		if next == n {
			return out
		}
		n = next
	}
}

// AffectedSuite is a suite type with Test methods that depend on a seed.
type AffectedSuite struct {
	// Node is the suite node. Whatever depends on it may run the methods.
	Node string
	// Methods are the node keys of the affected Test methods.
	Methods []string
}

// Suites returns the suite types in scope that have a Test method in r.
func (r *Reach) Suites() []AffectedSuite {
	if r.via == nil {
		return nil
	}
	var out []AffectedSuite
	for suite, methods := range r.g.suites {
		if !r.g.allowed(r.scope, suite) {
			continue
		}
		a := AffectedSuite{Node: r.g.keys[suite]}
		for _, m := range methods {
			if r.via[m] != unvisited {
				a.Methods = append(a.Methods, r.g.keys[m])
			}
		}
		if len(a.Methods) > 0 {
			slices.Sort(a.Methods)
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b AffectedSuite) int { return strings.Compare(a.Node, b.Node) })
	return out
}

// Forward returns the keys of the nodes that the start nodes depend on,
// within the scope: everything that running the start nodes can run. It
// follows the edge from a suite to its Test methods unless the suite is in
// skipSuites. It is the reverse of Dependents and exists so the graph can be
// checked against what tests are observed to execute.
func (g *Graph) Forward(start []string, scope *Scope, skipSuites []string) map[string]bool {
	g.fwdOnce.Do(func() {
		count := make([]uint32, len(g.keys)+1)
		for _, d := range g.deps {
			count[d+1]++
		}
		for i := 1; i < len(count); i++ {
			count[i] += count[i-1]
		}
		g.fwd = make([]uint32, len(g.deps))
		fill := slices.Clone(count[:len(g.keys)])
		for n := range g.keys {
			for _, d := range g.deps[g.start[n]:g.start[n+1]] {
				g.fwd[fill[d]] = uint32(n)
				fill[d]++
			}
		}
		g.fwdStart = count
	})
	skip := map[uint32]bool{}
	for _, s := range skipSuites {
		if n, ok := g.ids[s]; ok {
			skip[n] = true
		}
	}
	seen := make([]bool, len(g.keys))
	var queue []uint32
	push := func(n uint32) {
		if !seen[n] && g.allowed(scope, n) {
			seen[n] = true
			queue = append(queue, n)
		}
	}
	for _, s := range start {
		if n, ok := g.ids[s]; ok {
			push(n)
		}
	}
	out := map[string]bool{}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		out[g.keys[n]] = true
		for _, d := range g.fwd[g.fwdStart[n]:g.fwdStart[n+1]] {
			push(d)
		}
		if !skip[n] {
			for _, m := range g.suites[n] {
				push(m)
			}
		}
	}
	return out
}

// AnyDependent reports whether a node satisfying stop depends on seed in
// the whole graph. It stops at the first one.
func (g *Graph) AnyDependent(seed string, stop func(key string) bool) bool {
	n, ok := g.ids[seed]
	if !ok {
		return false
	}
	seen := map[uint32]bool{n: true}
	queue := []uint32{n}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if stop(g.keys[n]) {
			return true
		}
		for _, d := range g.deps[g.start[n]:g.start[n+1]] {
			if !seen[d] {
				seen[d] = true
				queue = append(queue, d)
			}
		}
	}
	return false
}
