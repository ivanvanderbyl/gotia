//go:build go1.27

// Package load type-checks packages from source, in parallel, in dependency
// order.
//
// Only the packages the caller asks to inspect are checked with function
// bodies. Their dependencies are checked for declarations alone, which is all
// an importer needs and costs a fraction of the time and memory.
package load

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"runtime"
	"strings"
	"sync"

	"github.com/ivanvanderbyl/gotia/internal/meta"
)

// Inspected is a package checked with function bodies and full type
// information. It is only valid during the Visit callback.
type Inspected struct {
	Meta  *meta.Package
	Fset  *token.FileSet
	Files []*ast.File
	Types *types.Package
	Info  *types.Info
	// Errors are type errors. A package with errors still has usable but
	// incomplete information, so callers must treat it as uncertain.
	Errors []error
}

// Universe checks the packages of one graph. Each package is checked once.
type Universe struct {
	graph *meta.Graph
	fset  *token.FileSet
	sizes types.Sizes
	sem   chan struct{}

	inspect map[string]bool
	visit   func(*Inspected)

	mu      sync.Mutex
	entries map[string]*entry

	// Checked counts the packages type-checked, split by whether bodies
	// were included.
	Full, DeclOnly int
}

type entry struct {
	once sync.Once
	pkg  *types.Package
	err  error
}

// New returns a universe over g. Packages named in inspect are checked with
// bodies and passed to visit, which may run on several goroutines at once.
func New(g *meta.Graph, inspect map[string]bool, visit func(*Inspected)) *Universe {
	return &Universe{
		graph:   g,
		fset:    token.NewFileSet(),
		sizes:   types.SizesFor("gc", runtime.GOARCH),
		sem:     make(chan struct{}, runtime.GOMAXPROCS(0)),
		inspect: inspect,
		visit:   visit,
		entries: make(map[string]*entry),
	}
}

// Run checks every inspected package and whatever those import. It returns
// the first error that prevented a package from being checked at all.
func (u *Universe) Run() error {
	var wg sync.WaitGroup
	errs := make(chan error, len(u.inspect))
	for id := range u.inspect {
		wg.Go(func() {
			if _, err := u.check(id); err != nil {
				errs <- fmt.Errorf("%s: %w", id, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	return <-errs
}

func (u *Universe) entry(id string) *entry {
	u.mu.Lock()
	defer u.mu.Unlock()
	e := u.entries[id]
	if e == nil {
		e = new(entry)
		u.entries[id] = e
	}
	return e
}

func (u *Universe) check(id string) (*types.Package, error) {
	if id == "unsafe" {
		return types.Unsafe, nil
	}
	e := u.entry(id)
	e.once.Do(func() { e.pkg, e.err = u.checkOnce(id) })
	return e.pkg, e.err
}

func (u *Universe) checkOnce(id string) (*types.Package, error) {
	mp := u.graph.Packages[id]
	if mp == nil {
		return nil, fmt.Errorf("package %q is not in the go list graph", id)
	}

	// Check imports first, without holding a CPU slot.
	var wg sync.WaitGroup
	for _, imp := range mp.Imports {
		if imp != "C" && imp != "unsafe" {
			wg.Go(func() { _, _ = u.check(imp) })
		}
	}
	wg.Wait()

	u.sem <- struct{}{}
	defer func() { <-u.sem }()

	full := u.inspect[id]
	mode := parser.SkipObjectResolution
	if full {
		mode |= parser.ParseComments // directives matter to the inspector
	}
	var files []*ast.File
	for _, name := range mp.SourceFiles() {
		f, err := parser.ParseFile(u.fset, name, nil, mode)
		if err != nil {
			return nil, err
		}
		if !full {
			for _, d := range f.Decls {
				// Empty the body instead of removing it: a generic
				// function without a body is a type error.
				if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
					fn.Body.List = nil
				}
			}
		}
		files = append(files, f)
	}

	var typeErrs []error
	cfg := &types.Config{
		IgnoreFuncBodies: !full,
		FakeImportC:      len(mp.CgoFiles) > 0,
		Sizes:            u.sizes,
		Error:            func(err error) { typeErrs = append(typeErrs, err) },
		Importer: importerFunc(func(path string) (*types.Package, error) {
			return u.check(mp.Resolve(path))
		}),
	}
	if mp.Module != nil && mp.Module.GoVersion != "" {
		cfg.GoVersion = "go" + mp.Module.GoVersion
	}
	var info *types.Info
	if full {
		info = &types.Info{
			Types:      make(map[ast.Expr]types.TypeAndValue),
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
			Instances:  make(map[*ast.Ident]types.Instance),
			Implicits:  make(map[ast.Node]types.Object),
		}
	}
	pkg, _ := cfg.Check(mp.Path(), u.fset, files, info)
	if pkg == nil {
		return nil, fmt.Errorf("type-check produced no package")
	}

	u.mu.Lock()
	if full {
		u.Full++
	} else {
		u.DeclOnly++
	}
	u.mu.Unlock()

	if full {
		u.visit(&Inspected{Meta: mp, Fset: u.fset, Files: files, Types: pkg, Info: info, Errors: typeErrs})
	} else if mp.Indexed() && len(typeErrs) > 0 {
		// A dependency inside the workspace that does not type-check makes
		// every importer's information unreliable.
		return pkg, fmt.Errorf("type errors in %s: %v", id, typeErrs[0])
	}
	return pkg, nil
}

type importerFunc func(string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// IsTestFile reports whether a file name is a Go test file.
func IsTestFile(name string) bool { return strings.HasSuffix(name, "_test.go") }
