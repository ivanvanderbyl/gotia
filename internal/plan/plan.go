//go:build go1.27

// Package plan decides which tests a change can affect.
//
// The decision is conservative by construction. Each step either proves that
// a test cannot observe the change or keeps the test:
//
//  1. Every changed file is classified. Go source of a workspace package is
//     compared declaration by declaration. Any other file marks a package
//     as changed in a way the analysis cannot read, or selects the full
//     suite when no rule says which packages read it.
//  2. A test binary runs in full when it links a package marked that way,
//     when its dependency graph changed in a way that runs different code at
//     start-up, or when its start-up code depends on a changed declaration.
//  3. Otherwise a test runs when it depends on a changed declaration in the
//     reference graph described in package facts.
package plan

import (
	"fmt"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"

	"github.com/ivanvanderbyl/gotia/internal/changes"
	"github.com/ivanvanderbyl/gotia/internal/declhash"
	"github.com/ivanvanderbyl/gotia/internal/facts"
	"github.com/ivanvanderbyl/gotia/internal/impact"
	"github.com/ivanvanderbyl/gotia/internal/index"
	"github.com/ivanvanderbyl/gotia/internal/load"
	"github.com/ivanvanderbyl/gotia/internal/meta"
)

// Options configure Build.
type Options struct {
	Source changes.Source
	// Dir is the directory inside the head tree where the go command runs.
	// It defaults to the root of the tree.
	Dir        string
	Patterns   []string
	BuildFlags []string
	Config     *Config
	Cache      index.Cache
	// Head, when set, keeps what Build loads from the head tree, so that
	// another Build of the same tree with another base does not load it
	// again.
	Head *Head
}

// Head is the package graph and the index of a head tree. Its zero value is
// ready for the first Build that is given it.
type Head struct {
	g   *meta.Graph
	idx *index.Index
}

// Plan is the set of tests to run for a change.
type Plan struct {
	Base     string   `json:"base"`
	Head     string   `json:"head"`
	Patterns []string `json:"patterns"`
	// Full is set when every test must run. Packages is then empty.
	Full *FullSuite `json:"full_suite,omitzero"`
	// Packages lists the test binaries with something to run.
	Packages []PackagePlan `json:"packages"`
	// Files says what each changed file was taken to mean.
	Files []FileChange `json:"files"`
	// Changed lists the changed declarations.
	Changed []ChangedDecl `json:"changed"`
	Stats   Stats         `json:"stats"`
	// Since is set when the plan was also compared with a later revision
	// than the base. It says what that comparison did to the plan.
	Since *Since `json:"since,omitzero"`
}

// FullSuite says why selection was not possible.
type FullSuite struct {
	Reason string `json:"reason"`
}

// PackagePlan is what to run in one test binary.
type PackagePlan struct {
	Package string `json:"package"`
	// Whole means every test in the package runs, and Reason says why.
	Whole  bool   `json:"whole,omitzero"`
	Reason string `json:"reason,omitzero"`
	// Tests are the selected tests when Whole is false.
	Tests []TestSelection `json:"tests,omitzero"`

	// total counts the top-level tests of the binary.
	total int
}

// TestSelection is one selected test.
type TestSelection struct {
	// Name is a top-level test, or "Runner/Method" for a testify suite
	// method.
	Name string `json:"name"`
	// Why is the chain of references from the test to a changed declaration.
	Why []string `json:"why"`
}

// FileChange is the classification of one changed file.
type FileChange struct {
	Path   string `json:"path"`
	Effect string `json:"effect"`
	Detail string `json:"detail,omitzero"`
}

// Effects of a changed file.
const (
	EffectIgnored      = "ignored"
	EffectExcluded     = "excluded-by-build-constraints"
	EffectDeclarations = "declarations"
	EffectNoSemantic   = "no-semantic-change"
	EffectEmbed        = "embedded-file"
	EffectPackage      = "package"
	EffectDependencies = "dependency-graph"
	EffectFull         = "full-suite"
)

// ChangedDecl is a declaration whose meaning changed.
type ChangedDecl struct {
	Package string `json:"package"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Change  string `json:"change"`
	File    string `json:"file"`
	Line    int    `json:"line,omitzero"`
	InTest  bool   `json:"in_test_file,omitzero"`
	// Coverage says what runs the declaration: "tests" when some test
	// depends on it, "start-up" when only package initialisation does, and
	// "none" when nothing in any test binary can reach it. It is only set
	// for functions and methods outside test files.
	Coverage string `json:"coverage,omitzero"`

	node string
}

// Stats describes the analysis.
type Stats struct {
	TestPackages     int `json:"test_packages"`
	SelectedPackages int `json:"selected_packages"`
	WholePackages    int `json:"whole_packages"`
	// WholeTests counts the top-level tests of the packages run in full.
	WholeTests      int         `json:"whole_package_tests"`
	SelectedTests   int         `json:"selected_tests"`
	TotalTests      int         `json:"total_tests"`
	Seeds           int         `json:"seeds"`
	GraphNodes      int         `json:"graph_nodes"`
	GraphEdges      int         `json:"graph_edges"`
	BaseGraphLoaded bool        `json:"base_graph_loaded"`
	Index           index.Stats `json:"index"`
	Millis          int64       `json:"analysis_ms"`
}

// side is one of the two trees being compared.
type side struct {
	root string
	g    *meta.Graph
	// src maps a file to the packages compiled from it. Paths are relative
	// to the root, with forward slashes.
	src      map[string][]*meta.Package
	ignored  map[string]bool
	embed    map[string][]string // file -> package paths
	dirs     map[string][]string // directory -> package paths
	mainDirs map[string]bool     // directories of the main modules
	effects  map[string]bool     // package ID -> has init effects
}

func canonical(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return dir
}

func newSide(root string, g *meta.Graph) *side {
	s := &side{root: canonical(root), g: g, src: map[string][]*meta.Package{}, ignored: map[string]bool{},
		embed: map[string][]string{}, dirs: map[string][]string{}, mainDirs: map[string]bool{}, effects: map[string]bool{}}
	relDirs := map[string]string{}
	rel := func(dir string) (string, bool) {
		if r, ok := relDirs[dir]; ok {
			return r, r != ""
		}
		r, err := filepath.Rel(s.root, canonical(dir))
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			r = ""
		} else {
			r = filepath.ToSlash(r)
		}
		relDirs[dir] = r
		return r, r != ""
	}
	add := func(m map[string][]string, key, pkg string) {
		if !slices.Contains(m[key], pkg) {
			m[key] = append(m[key], pkg)
		}
	}
	for _, id := range g.Order {
		p := g.Packages[id]
		if p.Module != nil && p.Module.Main && p.Module.Dir != "" {
			if d, ok := rel(p.Module.Dir); ok {
				s.mainDirs[d] = true
			}
		}
		if p.Standard || p.IsTestMain() || p.Dir == "" {
			continue
		}
		dir, ok := rel(p.Dir)
		if !ok {
			continue
		}
		add(s.dirs, dir, p.Path())
		for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
			if !filepath.IsAbs(name) {
				file := path.Join(dir, name)
				s.src[file] = append(s.src[file], p)
			}
		}
		for _, name := range p.IgnoredGoFiles {
			s.ignored[path.Join(dir, name)] = true
		}
		for _, name := range slices.Concat(p.EmbedFiles, p.TestEmbedFiles) {
			add(s.embed, path.Join(dir, filepath.ToSlash(name)), p.Path())
		}
		for _, name := range p.XTestEmbedFiles {
			add(s.embed, path.Join(dir, filepath.ToSlash(name)), strings.TrimSuffix(p.Path(), "_test")+"_test")
		}
	}
	return s
}

// owner returns the packages of the nearest directory at or above file that
// holds a package.
func (s *side) owner(file string) []string {
	if s == nil {
		return nil
	}
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if pkgs := s.dirs[dir]; len(pkgs) > 0 {
			return pkgs
		}
		if dir == "." || dir == "/" {
			return nil
		}
	}
}

// packagesOf returns the import paths of the packages compiled from file.
func (s *side) packagesOf(file string) (paths []string, indexed bool) {
	if s == nil {
		return nil, false
	}
	indexed = true
	for _, p := range s.src[file] {
		if !slices.Contains(paths, p.Path()) {
			paths = append(paths, p.Path())
		}
		indexed = indexed && p.Indexed()
	}
	return paths, indexed && len(paths) > 0
}

// initEffects reports whether linking p runs code at start-up.
func (s *side) initEffects(p *meta.Package, idx *index.Index) bool {
	if v, ok := s.effects[p.ID]; ok {
		return v
	}
	v := func() bool {
		if p.HasNonGoCode() {
			return true
		}
		if idx != nil && p.Indexed() {
			f := idx.Packages[p.Path()]
			return f == nil || f.InitEffects
		}
		for _, name := range p.SourceFiles() {
			src, err := os.ReadFile(name)
			if err != nil {
				return true
			}
			fp, err := declhash.Parse(name, src)
			if err != nil || fp.Cgo || fp.Linkname {
				return true
			}
			for _, d := range fp.Decls {
				if d.Kind == 'i' || d.Impure {
					return true
				}
			}
		}
		return false
	}()
	s.effects[p.ID] = v
	return v
}

type parsed struct {
	base, head       *declhash.File
	baseErr, headErr error
}

type builder struct {
	opts  Options
	plan  *Plan
	head  *side
	base  *side
	idx   *index.Index
	files []changes.File
	fps   map[string]*parsed

	seeds   map[string]bool
	changed map[string]*ChangedDecl
	// dirty maps a package path to the reason every test binary that links
	// the package must run in full.
	dirty map[string]string
}

func (b *builder) full(format string, args ...any) *Plan {
	b.plan.Full = &FullSuite{Reason: fmt.Sprintf(format, args...)}
	b.plan.Packages = nil
	return b.plan
}

func (b *builder) note(file, effect, detail string) {
	b.plan.Files = append(b.plan.Files, FileChange{Path: file, Effect: effect, Detail: detail})
}

func isGoFile(file string) bool { return strings.HasSuffix(file, ".go") }

func isModuleFile(file string) bool {
	switch path.Base(file) {
	case "go.mod", "go.sum":
		return true
	}
	return file == "vendor/modules.txt" || strings.HasSuffix(file, "/vendor/modules.txt")
}

func importPaths(f *declhash.File) []string {
	out := make([]string, 0, len(f.Imports))
	for _, imp := range f.Imports {
		out = append(out, imp.Path)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Build computes the plan. An error means the analysis could not be
// completed, and the caller must then run every test.
func Build(opts Options) (*Plan, error) {
	start := time.Now()
	if opts.Config == nil {
		opts.Config = &Config{}
	}
	if len(opts.Patterns) == 0 {
		opts.Patterns = []string{"./..."}
	}
	files, err := opts.Source.Files()
	if err != nil {
		return nil, err
	}
	root := canonical(opts.Source.Root())
	if opts.Dir == "" {
		opts.Dir = root
	}
	b := &builder{opts: opts, files: files, fps: map[string]*parsed{}, seeds: map[string]bool{},
		changed: map[string]*ChangedDecl{}, dirty: map[string]string{}}
	b.plan = &Plan{Patterns: opts.Patterns, Packages: []PackagePlan{}, Files: []FileChange{}, Changed: []ChangedDecl{}}
	b.plan.Base, b.plan.Head = opts.Source.Describe()
	defer func() { b.plan.Stats.Millis = time.Since(start).Milliseconds() }()
	if len(files) == 0 {
		return b.plan, nil
	}

	// The cheap checks that settle the whole plan come first.
	needBase := false
	for _, f := range files {
		name := path.Base(f.Path)
		switch {
		case opts.Config.full(f.Path):
			return b.full("%s matches a full rule", f.Path), nil
		case opts.Config.ignored(f.Path) && !isGoFile(f.Path):
			// An ignored Go file is still parsed: whether the rule
			// applies depends on whether the file is compiled.
		case name == "go.work" || name == "go.work.sum":
			return b.full("%s changed", f.Path), nil
		case isModuleFile(f.Path):
			needBase = true
		case isGoFile(f.Path):
			p := &parsed{}
			b.fps[f.Path] = p
			if f.BaseExists {
				p.base, p.baseErr = declhash.Parse(f.Path, f.Base)
			}
			if f.HeadExists {
				p.head, p.headErr = declhash.Parse(f.Path, f.Head)
			}
			if p.base == nil || p.head == nil || p.base.Header != p.head.Header ||
				!slices.Equal(importPaths(p.base), importPaths(p.head)) {
				// The set of files or the imports of a package may differ.
				needBase = true
			}
		}
	}

	if opts.Head == nil {
		opts.Head = &Head{}
	}
	if opts.Head.g == nil {
		opts.Head.g, err = meta.Load(meta.Options{Dir: opts.Dir, BuildFlags: opts.BuildFlags, Patterns: opts.Patterns})
		if err != nil {
			return nil, fmt.Errorf("head: %w", err)
		}
	}
	g := opts.Head.g
	b.head = newSide(root, g)

	if needBase {
		baseRoot, release, err := opts.Source.BaseTree()
		if err != nil {
			return nil, fmt.Errorf("base tree: %w", err)
		}
		defer release()
		baseDir := baseRoot
		if rel, err := filepath.Rel(root, canonical(opts.Dir)); err == nil && rel != "." {
			baseDir = filepath.Join(baseRoot, rel)
		}
		bg, err := meta.Load(meta.Options{Dir: baseDir, BuildFlags: opts.BuildFlags, Patterns: opts.Patterns})
		if err != nil {
			return b.full("the base revision does not load, so there is nothing to compare with: %v", err), nil
		}
		b.base = newSide(baseRoot, bg)
		b.plan.Stats.BaseGraphLoaded = true
	}

	// Classify once without the index, which is the expensive part, to find
	// the changes that select the full suite whatever the index says.
	for pass := range 2 {
		if pass == 1 {
			if opts.Head.idx == nil {
				opts.Head.idx, err = index.Build(g, opts.Cache, opts.BuildFlags)
				if err != nil {
					return nil, fmt.Errorf("index: %w", err)
				}
			}
			b.idx = opts.Head.idx
			b.plan.Stats.Index = b.idx.Stats
			b.plan.Files = b.plan.Files[:0]
			clear(b.seeds)
			clear(b.changed)
			clear(b.dirty)
		}
		for _, f := range files {
			if reason, err := b.classify(f); err != nil {
				return nil, err
			} else if reason != "" {
				b.note(f.Path, EffectFull, reason)
				return b.full("%s: %s", f.Path, reason), nil
			}
		}
	}
	if err := b.selectTests(); err != nil {
		return nil, err
	}
	return b.plan, nil
}

// Target is a function found by Locate.
type Target struct {
	Package string
	// Name is the function name, or "Type.Method".
	Name string
	// File is the absolute path of the file, and Line and End the lines the
	// declaration spans.
	File      string
	Line, End int
	// PackageDir and PackageName are where and under what name the package
	// is compiled.
	PackageDir, PackageName string
	// Runs are the tests that depend on the function, one entry per test
	// or testify suite method.
	Runs []TestRun
}

// TestRun is one test that can be run on its own.
type TestRun struct {
	// Package is the package whose test binary holds the test, and Dir its
	// directory.
	Package, Dir string
	// Name is a top-level test, or "Runner/Method" for a suite method.
	Name string
	// Why is the chain of references from the test to the function. It is
	// empty when the whole package was selected, and Reason then says why.
	Why    []string
	Reason string
}

// Locate finds the function declared around file:line and the tests that
// depend on it. file is absolute or relative to opts.Dir.
func Locate(opts Options, file string, line int) (*Target, error) {
	if len(opts.Patterns) == 0 {
		opts.Patterns = []string{"./..."}
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(opts.Dir, file)
	}
	file = canonical(file)
	g, err := meta.Load(meta.Options{Dir: opts.Dir, BuildFlags: opts.BuildFlags, Patterns: opts.Patterns})
	if err != nil {
		return nil, err
	}
	var owner *meta.Package
	for _, id := range g.Order {
		p := g.Packages[id]
		if !p.Indexed() || p.IsRecompiled() {
			continue
		}
		for _, src := range p.SourceFiles() {
			if canonical(src) == file && (owner == nil || p.IsInternalTest()) {
				owner = p
			}
		}
	}
	if owner == nil {
		return nil, fmt.Errorf("%s is not a source file of a package matched by %s", file, strings.Join(opts.Patterns, " "))
	}
	if load.IsTestFile(file) {
		return nil, fmt.Errorf("%s is a test file", file)
	}
	idx, err := index.Build(g, opts.Cache, opts.BuildFlags)
	if err != nil {
		return nil, err
	}
	fp := idx.Packages[owner.Path()]
	if fp == nil {
		return nil, fmt.Errorf("no facts for %s", owner.Path())
	}
	var found *facts.Decl
	for i, d := range fp.Decls {
		if d.File == filepath.Base(file) && (d.Kind == 'f' || d.Kind == 'm') && d.Line <= line && line <= d.End {
			found = &fp.Decls[i]
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%s:%d is not inside a function or method", file, line)
	}
	b := &builder{opts: opts, idx: idx, head: newSide(opts.Dir, g), seeds: map[string]bool{},
		changed: map[string]*ChangedDecl{}, dirty: map[string]string{}}
	b.plan = &Plan{Patterns: opts.Patterns, Packages: []PackagePlan{}, Files: []FileChange{}, Changed: []ChangedDecl{}}
	b.seed(facts.DeclNode(owner.Path(), found.Key))
	if err := b.selectTests(); err != nil {
		return nil, err
	}
	t := &Target{Package: owner.Path(), Name: found.Key, File: file, Line: found.Line, End: found.End,
		PackageDir: owner.Dir, PackageName: owner.Name}
	dirs := map[string]string{}
	for _, p := range g.Packages {
		dirs[p.Path()] = p.Dir
	}
	for _, pp := range b.plan.Packages {
		dir := dirs[pp.Package]
		if !pp.Whole {
			for _, sel := range pp.Tests {
				t.Runs = append(t.Runs, TestRun{Package: pp.Package, Dir: dir, Name: sel.Name, Why: sel.Why})
			}
			continue
		}
		// The whole binary depends on the function. Its tests are still
		// run one at a time, so that each can be told apart.
		var names []string
		for _, path := range []string{pp.Package, pp.Package + "_test"} {
			fp := idx.Packages[path]
			if fp == nil {
				continue
			}
			for _, test := range fp.Tests {
				if test.Kind == 'M' {
					continue
				}
				methods := 0
				for _, s := range test.Suites {
					for _, m := range s.Methods {
						names = append(names, test.Name+"/"+m.Name)
						methods++
					}
				}
				if methods == 0 {
					names = append(names, test.Name)
				}
			}
		}
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			t.Runs = append(t.Runs, TestRun{Package: pp.Package, Dir: dir, Name: name, Reason: pp.Reason})
		}
	}
	return t, nil
}

// classify records what one changed file means. A non-empty reason selects
// the full suite.
func (b *builder) classify(f changes.File) (reason string, err error) {
	cfg := b.opts.Config
	// Go source that is compiled into the build is always analysed. An
	// ignore rule cannot hide it, and a map rule only adds to what the
	// analysis finds.
	compiled := false
	if isGoFile(f.Path) {
		headPkgs, _ := b.head.packagesOf(f.Path)
		basePkgs, _ := b.base.packagesOf(f.Path)
		compiled = len(headPkgs)+len(basePkgs) > 0
	}
	if !compiled {
		switch {
		case cfg.ignored(f.Path):
			b.note(f.Path, EffectIgnored, "matches an ignore rule")
			return "", nil
		case builtinIgnored(f.Path) && len(cfg.mapped(f.Path)) == 0:
			b.note(f.Path, EffectIgnored, "ignored by default")
			return "", nil
		}
	}
	if isGoFile(f.Path) {
		// Tests that read Go source from disk can observe any edit.
		b.seed(facts.SourceNode)
	}
	if pkgs := cfg.mapped(f.Path); len(pkgs) > 0 {
		for _, pkg := range pkgs {
			if !b.knownPackage(pkg) {
				return fmt.Sprintf("a map rule names %s, which is not a package of this build", pkg), nil
			}
			b.markDirty(pkg, "mapped file "+f.Path+" changed")
		}
		b.note(f.Path, EffectPackage, "map rule: "+strings.Join(pkgs, ", "))
		if !compiled {
			return "", nil
		}
	}

	dir := path.Dir(f.Path)
	if isModuleFile(f.Path) && (b.head.mainDirs[dir] || b.base.mainDirs[dir] || strings.HasSuffix(f.Path, "vendor/modules.txt")) {
		if path.Base(f.Path) == "go.mod" {
			if reason := goModDirectives(f); reason != "" {
				return reason, nil
			}
		}
		b.note(f.Path, EffectDependencies, "each test binary's dependencies are compared with the base")
		return "", nil
	}

	if isGoFile(f.Path) {
		headPkgs, headIndexed := b.head.packagesOf(f.Path)
		basePkgs, baseIndexed := b.base.packagesOf(f.Path)
		if b.base == nil && f.BaseExists {
			// Without a base graph the file set and imports of every
			// package are unchanged, so the file belongs where it did.
			basePkgs, baseIndexed = headPkgs, headIndexed
		}
		if len(headPkgs) == 0 && len(basePkgs) == 0 {
			headIgnored := f.HeadExists && b.head.ignored[f.Path]
			baseIgnored := f.BaseExists && b.head.ignored[f.Path]
			if b.base != nil {
				baseIgnored = f.BaseExists && b.base.ignored[f.Path]
			}
			if (headIgnored || !f.HeadExists) && (baseIgnored || !f.BaseExists) {
				b.note(f.Path, EffectExcluded, "not compiled for this platform and build tags, before or after")
				return "", nil
			}
			return b.asset(f), nil
		}
		p := b.fps[f.Path]
		if len(headPkgs) > 0 && p.headErr != nil {
			return "", fmt.Errorf("%s: %w", f.Path, p.headErr)
		}
		if (len(headPkgs) > 0 && !headIndexed) || (len(basePkgs) > 0 && !baseIndexed) {
			for _, pkg := range slices.Concat(headPkgs, basePkgs) {
				b.markDirty(pkg, f.Path+" changed in a package outside the main module")
			}
			b.note(f.Path, EffectPackage, "source of a package outside the main module")
			return "", nil
		}
		base, head := p.base, p.head
		if len(basePkgs) == 0 || p.baseErr != nil {
			base = nil
		}
		if len(headPkgs) == 0 {
			head = nil
		}
		before := len(b.seeds)
		for _, pkg := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(headPkgs, basePkgs)))) {
			hb, bb := head, base
			if !slices.Contains(headPkgs, pkg) {
				hb = nil
			}
			if !slices.Contains(basePkgs, pkg) {
				bb = nil
			}
			if err := b.diffFile(pkg, f.Path, bb, hb); err != nil {
				return "", err
			}
		}
		if len(b.seeds) == before {
			b.note(f.Path, EffectNoSemantic, "only comments or formatting differ")
		} else {
			b.note(f.Path, EffectDeclarations, fmt.Sprintf("%d changed nodes", len(b.seeds)-before))
		}
		return "", nil
	}

	if pkgs := b.head.embed[f.Path]; len(pkgs) > 0 {
		for _, pkg := range pkgs {
			found := b.idx == nil
			if fp := b.packageFacts(pkg); fp != nil {
				for _, d := range fp.Decls {
					if d.Embed {
						b.seed(facts.DeclNode(pkg, d.Key))
						b.declChanged(pkg, d.Key, 'v', "embedded file changed", d.File, d.Line, d.Test)
						found = true
					}
				}
			}
			if !found {
				b.markDirty(pkg, "embedded file "+f.Path+" changed")
			}
		}
		b.note(f.Path, EffectEmbed, "embedded by "+strings.Join(pkgs, ", "))
		return "", nil
	}
	return b.asset(f), nil
}

// asset handles a file whose readers are unknown: the package whose
// directory holds it is assumed to read it.
func (b *builder) asset(f changes.File) string {
	owners := slices.Concat(b.head.owner(f.Path), b.base.owner(f.Path))
	if len(owners) == 0 {
		return "it is not in a package directory and no ignore or map rule covers it"
	}
	slices.Sort(owners)
	owners = slices.Compact(owners)
	for _, pkg := range owners {
		b.markDirty(pkg, "file "+f.Path+" changed")
	}
	b.note(f.Path, EffectPackage, "assumed to be read by "+strings.Join(owners, ", "))
	return ""
}

// packageFacts returns the facts of a package, or nil during the first
// classification pass, which runs before the index exists.
func (b *builder) packageFacts(pkg string) *facts.Package {
	if b.idx == nil {
		return nil
	}
	return b.idx.Packages[pkg]
}

func (b *builder) knownPackage(pkg string) bool {
	for _, p := range b.head.g.Packages {
		if p.Path() == pkg {
			return true
		}
	}
	return false
}

func (b *builder) markDirty(pkg, reason string) {
	if _, ok := b.dirty[pkg]; !ok {
		b.dirty[pkg] = reason
	}
}

func (b *builder) seed(node string) { b.seeds[node] = true }

var kindNames = map[byte]string{'f': "func", 'm': "method", 't': "type", 'v': "var", 'c': "const", 'i': "init"}

func (b *builder) declChanged(pkg, key string, kind byte, change, file string, line int, test bool) {
	node := facts.DeclNode(pkg, key)
	if b.changed[node] != nil {
		return
	}
	b.changed[node] = &ChangedDecl{Package: pkg, Name: key, Kind: kindNames[kind], Change: change,
		File: file, Line: line, InTest: test, node: node}
}

// goModDirectives returns a reason for the full suite when go.mod changed in
// a way that changes how every package is compiled.
func goModDirectives(f changes.File) string {
	if !f.BaseExists || !f.HeadExists {
		return "a main module was added or removed"
	}
	base, err := modfile.ParseLax(f.Path, f.Base, nil)
	if err != nil {
		return "the base go.mod does not parse"
	}
	head, err := modfile.ParseLax(f.Path, f.Head, nil)
	if err != nil {
		return "go.mod does not parse"
	}
	str := func(m *modfile.File) string {
		var sb strings.Builder
		if m.Module != nil {
			fmt.Fprintf(&sb, "module %s\n", m.Module.Mod.Path)
		}
		if m.Go != nil {
			fmt.Fprintf(&sb, "go %s\n", m.Go.Version)
		}
		if m.Toolchain != nil {
			fmt.Fprintf(&sb, "toolchain %s\n", m.Toolchain.Name)
		}
		for _, g := range m.Godebug {
			fmt.Fprintf(&sb, "godebug %s=%s\n", g.Key, g.Value)
		}
		return sb.String()
	}
	if str(base) != str(head) {
		return "the module path, go version, toolchain or godebug settings changed"
	}
	return ""
}

func universe(name string) bool { return types.Universe.Lookup(name) != nil }

// diffFile turns the difference between two versions of a source file of
// one package into changed nodes. A nil side means the file is not part of
// the package on that side.
func (b *builder) diffFile(pkg, file string, base, head *declhash.File) error {
	test := load.IsTestFile(file)
	initNode := facts.DeclNode(pkg, "init")
	if test {
		initNode = facts.DeclNode(pkg, "init~test")
	}
	one := func(key string, d *declhash.Decl, change string, impure, sigChanged bool) error {
		switch key {
		case declhash.InitKey:
			b.seed(initNode)
			return nil
		case declhash.BlankKey:
			if impure {
				b.seed(initNode)
			}
			return nil
		}
		node := facts.DeclNode(pkg, key)
		b.seed(node)
		b.declChanged(pkg, key, d.Kind, change, file, d.Line, test)
		if impure {
			b.seed(initNode)
		}
		switch d.Kind {
		case 't':
			b.seed(facts.BoxPrefix + node)
		case 'm':
			// A different method set changes which interfaces the type
			// satisfies and which promoted methods it hides.
			typ, name, _ := strings.Cut(key, ".")
			if change != "modified" || sigChanged {
				if change == "added" && b.plainSuiteTest(pkg, typ, name) {
					break
				}
				b.seed(facts.DeclNode(pkg, typ))
				b.seed(facts.BoxPrefix + facts.DeclNode(pkg, typ))
			}
		}
		if change == "removed" && d.Kind != 'm' && universe(key) {
			// Uses of the name now mean the predeclared identifier.
			return b.seedUsers(pkg, key)
		}
		return nil
	}
	all := func(fp *declhash.File, change string) error {
		for key, d := range fp.Decls {
			if err := one(key, d, change, d.Impure, true); err != nil {
				return err
			}
		}
		return nil
	}

	switch {
	case base == nil && head == nil:
		return nil
	case base == nil:
		return all(head, "added")
	case head == nil:
		return all(base, "removed")
	}
	if base.Header != head.Header {
		b.seed(initNode)
		if err := all(base, "modified"); err != nil {
			return err
		}
		return all(head, "modified")
	}

	// A changed import can give an unchanged declaration a new meaning.
	var added, removed []declhash.Import
	for _, imp := range head.Imports {
		if !slices.Contains(base.Imports, imp) {
			added = append(added, imp)
		}
	}
	for _, imp := range base.Imports {
		if !slices.Contains(head.Imports, imp) {
			removed = append(removed, imp)
		}
	}
	rebind := len(added) > 0 && len(removed) > 0
	for _, imp := range slices.Concat(added, removed) {
		switch {
		case imp.Name == "_":
			b.seed(initNode)
		case imp.Name == ".":
			rebind = true
		case imp.Name != "":
			rebind = rebind || universe(imp.Name)
		default:
			rebind = rebind || slices.ContainsFunc(strings.Split(imp.Path, "/"), universe)
		}
	}

	keys := map[string]bool{}
	for k := range base.Decls {
		keys[k] = true
	}
	for k := range head.Decls {
		keys[k] = true
	}
	for key := range keys {
		bd, hd := base.Decls[key], head.Decls[key]
		var err error
		switch {
		case bd == nil:
			err = one(key, hd, "added", hd.Impure, true)
		case hd == nil:
			err = one(key, bd, "removed", bd.Impure, true)
		case bd.Hash != hd.Hash || rebind:
			err = one(key, hd, "modified", bd.Impure || hd.Impure, bd.Sig != hd.Sig || bd.Kind != hd.Kind)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// plainSuiteTest reports whether a method added to a type is a testify
// suite test that no interface in the workspace could be asking for. Such
// a method only adds one test; it does not change what the type is.
func (b *builder) plainSuiteTest(pkg, typ, name string) bool {
	if name == "Test" || !strings.HasPrefix(name, "Test") {
		return false
	}
	fp := b.packageFacts(pkg)
	if fp == nil || !slices.ContainsFunc(fp.SuiteTypes, func(s facts.SuiteType) bool { return s.Type == typ }) {
		return false
	}
	for _, p := range b.idx.Packages {
		if _, found := slices.BinarySearch(p.IfaceMethods, name); found {
			return false
		}
	}
	return true
}

// seedUsers marks every declaration of a package that uses an identifier.
func (b *builder) seedUsers(pkg, name string) error {
	if b.idx == nil {
		return nil
	}
	for _, p := range b.head.g.Packages {
		if p.Path() != pkg || !p.Indexed() {
			continue
		}
		for _, file := range p.SourceFiles() {
			fp, err := b.idx.File(file)
			if err != nil {
				return err
			}
			for key, d := range fp.Decls {
				if _, found := slices.BinarySearch(d.Idents, name); !found {
					continue
				}
				switch key {
				case declhash.InitKey, declhash.BlankKey:
					b.seed(facts.DeclNode(pkg, "init"))
					b.seed(facts.DeclNode(pkg, "init~test"))
				default:
					b.seed(facts.DeclNode(pkg, key))
				}
			}
		}
	}
	return nil
}

// closure returns the packages a test binary links, keyed by import path.
func closure(g *meta.Graph, id string) map[string]*meta.Package {
	out := map[string]*meta.Package{}
	for dep := range g.Closure(id) {
		if p := g.Packages[dep]; p != nil && !p.IsTestMain() {
			out[p.Path()] = p
		}
	}
	return out
}

func identity(p *meta.Package) string {
	switch {
	case p.Standard:
		return "std"
	case p.Indexed():
		return "main"
	}
	return p.Module.Identity()
}

// describe renders a graph node for people.
func describe(node string) string {
	switch {
	case node == facts.SourceNode:
		return "Go source files read from disk"
	case strings.HasPrefix(node, facts.BoxPrefix):
		return "values of " + declName(node[len(facts.BoxPrefix):]) + " passed as an interface"
	case strings.HasPrefix(node, facts.SuitePrefix):
		return "test methods of suite " + declName(node[len(facts.SuitePrefix):])
	case strings.HasPrefix(node, facts.DispatchPrefix):
		name, _, _ := strings.Cut(node[len(facts.DispatchPrefix):], "/")
		return "interface method call ." + name + "()"
	case strings.HasSuffix(node, facts.TestInitSuffix):
		return "test file initialisation of " + strings.TrimSuffix(node, facts.TestInitSuffix)
	case strings.HasSuffix(node, facts.InitSuffix):
		return "initialisation of " + strings.TrimSuffix(node, facts.InitSuffix)
	}
	return declName(node)
}

func declName(node string) string {
	pkg, key, ok := strings.Cut(node, "#")
	if !ok {
		return node
	}
	if typ, method, ok := strings.Cut(key, "."); ok {
		return fmt.Sprintf("(%s.%s).%s", pkg, typ, method)
	}
	return pkg + "." + key
}

func describePath(nodes []string) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = describe(n)
	}
	return out
}

type binaryTest struct {
	name   string
	node   string
	suites []facts.Suite
}

// binary is one test binary being planned.
type binary struct {
	pkg string
	// links are the packages the binary links, keyed by import path.
	links  map[string]*meta.Package
	linked []string
	tests  []binaryTest
	// roots are the nodes that run before or around every test.
	roots []string
	out   *PackagePlan
}

// selectTests fills in the plan from the changed nodes and dirty packages.
func (b *builder) selectTests() error {
	seeds := make([]string, 0, len(b.seeds))
	for s := range b.seeds {
		seeds = append(seeds, s)
	}
	slices.Sort(seeds)
	graph := impact.New(b.idx.Packages)
	b.plan.Stats.Seeds = len(seeds)
	b.plan.Stats.GraphNodes, b.plan.Stats.GraphEdges = graph.Len()

	var baseBins map[string]*meta.Package
	if b.base != nil {
		baseBins = b.base.g.TestBinaries()
	}
	bins := b.head.g.TestBinaries()
	var all []*binary
	for pkg, bin := range bins {
		if bin.DepOnly {
			continue
		}
		bn := &binary{pkg: pkg, links: closure(b.head.g, bin.ID)}
		for p := range bn.links {
			bn.linked = append(bn.linked, p)
		}
		slices.Sort(bn.linked)
		for _, path := range []string{pkg, pkg + "_test"} {
			fp := b.idx.Packages[path]
			if fp == nil {
				continue
			}
			for _, t := range fp.Tests {
				node := facts.DeclNode(path, t.Name)
				if t.Kind == 'M' {
					bn.roots = append(bn.roots, node)
					continue
				}
				bn.tests = append(bn.tests, binaryTest{t.Name, node, t.Suites})
			}
		}
		slices.SortFunc(bn.tests, func(x, y binaryTest) int { return strings.Compare(x.name, y.name) })
		for _, p := range bn.linked {
			if bn.links[p].Indexed() {
				bn.roots = append(bn.roots, p+facts.InitSuffix)
			}
		}
		bn.roots = append(bn.roots, pkg+facts.TestInitSuffix, pkg+"_test"+facts.TestInitSuffix)
		all = append(all, bn)
		b.plan.Stats.TotalTests += len(bn.tests)
	}
	slices.SortFunc(all, func(x, y *binary) int { return strings.Compare(x.pkg, y.pkg) })
	b.plan.Stats.TestPackages = len(all)

	// What the package graph alone decides.
	for _, bn := range all {
		if reason := b.graphReason(bn, baseBins); reason != "" {
			bn.out = &PackagePlan{Package: bn.pkg, Whole: true, Reason: reason}
		}
	}

	// What the reference graph decides, one binary at a time: a chain of
	// references only counts if every link of it is linked into the binary.
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for _, bn := range all {
		if bn.out != nil {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			bn.out = selectIn(graph, seeds, bn)
		})
	}
	wg.Wait()

	for _, bn := range all {
		if bn.out == nil {
			continue
		}
		bn.out.total = len(bn.tests)
		b.plan.Packages = append(b.plan.Packages, *bn.out)
		b.plan.Stats.SelectedPackages++
		if bn.out.Whole {
			b.plan.Stats.WholePackages++
			b.plan.Stats.WholeTests += len(bn.tests)
		}
		b.plan.Stats.SelectedTests += len(bn.out.Tests)
	}
	b.reportChanged(graph)
	return nil
}

// graphReason returns why a binary must run in full because of what it
// links, or "".
func (b *builder) graphReason(bn *binary, baseBins map[string]*meta.Package) string {
	for _, p := range bn.linked {
		if reason, ok := b.dirty[p]; ok {
			return fmt.Sprintf("links %s: %s", p, reason)
		}
	}
	if b.base == nil {
		return ""
	}
	bb := baseBins[bn.pkg]
	if bb == nil {
		return "the package has no tests at the base"
	}
	before := closure(b.base.g, bb.ID)
	for _, p := range bn.linked {
		hp, bp := bn.links[p], before[p]
		switch {
		case bp == nil:
			if b.head.initEffects(hp, b.idx) {
				return fmt.Sprintf("now links %s, which runs code at start-up", p)
			}
		case identity(hp) != identity(bp):
			return fmt.Sprintf("dependency %s changed: %s -> %s", p, identity(bp), identity(hp))
		}
	}
	gone := make([]string, 0)
	for p := range before {
		if bn.links[p] == nil {
			gone = append(gone, p)
		}
	}
	slices.Sort(gone)
	for _, p := range gone {
		if b.base.initEffects(before[p], nil) {
			return fmt.Sprintf("no longer links %s, which ran code at start-up", p)
		}
	}
	return ""
}

// selectIn returns what to run in one binary, or nil for nothing.
func selectIn(graph *impact.Graph, seeds []string, bn *binary) *PackagePlan {
	var indexed []string
	for _, p := range bn.linked {
		if bn.links[p].Indexed() {
			indexed = append(indexed, p)
		}
	}
	scope := graph.Scope(indexed, bn.pkg, bn.pkg+"_test")
	reach := graph.Dependents(seeds, scope)
	if reach.Count() == 0 {
		return nil
	}
	whole := func(reason string) *PackagePlan {
		return &PackagePlan{Package: bn.pkg, Whole: true, Reason: reason}
	}
	for _, root := range bn.roots {
		if why := reach.Path(root); why != nil {
			return whole("start-up code depends on a change: " + strings.Join(describePath(why), " -> "))
		}
	}

	type suiteReach struct {
		impact.AffectedSuite
		runners *impact.Reach
	}
	var suites []suiteReach
	for _, s := range reach.Suites() {
		sr := suiteReach{s, graph.Dependents([]string{s.Node}, scope)}
		for _, root := range bn.roots {
			if sr.runners.Has(root) {
				return whole(fmt.Sprintf("start-up code may run %s, and %s changed", describe(s.Node), describe(s.Methods[0])))
			}
		}
		suites = append(suites, sr)
	}

	var selected []TestSelection
	for _, t := range bn.tests {
		if why := reach.Path(t.node); why != nil {
			selected = append(selected, TestSelection{Name: t.name, Why: describePath(why)})
			continue
		}
		var sub []TestSelection
		wholeTest := false
		for _, s := range suites {
			if !s.runners.Has(t.node) {
				continue
			}
			for _, method := range s.Methods {
				name := ""
				for _, st := range t.suites {
					for _, m := range st.Methods {
						if m.Node == method {
							name = m.Name
						}
					}
				}
				why := describePath(reach.Path(method))
				if name == "" {
					// The test may run the method, but not through a
					// suite.Run call that names the suite type.
					selected = append(selected, TestSelection{Name: t.name,
						Why: slices.Concat(describePath(s.runners.Path(t.node)), why)})
					wholeTest = true
					break
				}
				sub = append(sub, TestSelection{Name: t.name + "/" + name, Why: why})
			}
			if wholeTest {
				break
			}
		}
		if !wholeTest {
			selected = append(selected, sub...)
		}
	}
	if len(selected) == 0 {
		return nil
	}
	slices.SortFunc(selected, func(x, y TestSelection) int { return strings.Compare(x.Name, y.Name) })
	selected = slices.CompactFunc(selected, func(x, y TestSelection) bool { return x.Name == y.Name })
	return &PackagePlan{Package: bn.pkg, Tests: selected}
}

// reportChanged lists the changed declarations and whether any test depends
// on each changed function.
func (b *builder) reportChanged(graph *impact.Graph) {
	isTest := map[string]bool{}
	for path, fp := range b.idx.Packages {
		for _, t := range fp.Tests {
			if t.Kind != 'M' {
				isTest[facts.DeclNode(path, t.Name)] = true
			}
		}
		for _, st := range fp.SuiteTypes {
			for _, key := range st.Methods {
				isTest[facts.DeclNode(path, key)] = true
			}
		}
	}
	for _, cd := range b.changed {
		if !cd.InTest && cd.Change != "removed" && (cd.Kind == "func" || cd.Kind == "method") {
			switch {
			case graph.AnyDependent(cd.node, func(key string) bool { return isTest[key] }):
				cd.Coverage = "tests"
			case graph.AnyDependent(cd.node, func(key string) bool {
				return strings.HasSuffix(key, facts.InitSuffix) || strings.HasSuffix(key, facts.TestInitSuffix)
			}):
				cd.Coverage = "start-up"
			default:
				cd.Coverage = "none"
			}
		}
		b.plan.Changed = append(b.plan.Changed, *cd)
	}
	slices.SortFunc(b.plan.Changed, func(x, y ChangedDecl) int {
		if c := strings.Compare(x.File, y.File); c != 0 {
			return c
		}
		if x.Line != y.Line {
			return x.Line - y.Line
		}
		return strings.Compare(x.Name, y.Name)
	})
}
