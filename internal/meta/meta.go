//go:build go1.27

// Package meta loads the package graph of a workspace with `go list`.
//
// Every entry `go list -deps -test` prints becomes one Package, including the
// variants that only exist inside a test binary. Their IDs are the strings the
// go command prints, such as "p [q.test]".
package meta

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Module is the module a package belongs to.
type Module struct {
	Path      string  `json:"Path"`
	Version   string  `json:"Version,omitzero"`
	Main      bool    `json:"Main,omitzero"`
	Dir       string  `json:"Dir,omitzero"`
	GoVersion string  `json:"GoVersion,omitzero"`
	Replace   *Module `json:"Replace,omitzero"`
}

// Identity is what distinguishes one resolved copy of a module from another.
func (m *Module) Identity() string {
	if m == nil {
		return ""
	}
	if r := m.Replace; r != nil {
		// For a directory replacement r.Path is the path as written in
		// go.mod, which is the same in two checkouts of one tree.
		return m.Path + "=>" + r.Path + "@" + r.Version
	}
	return m.Path + "@" + m.Version
}

// PkgError is an error the go command attached to a package.
type PkgError struct {
	Err string `json:"Err"`
}

// Package is one entry of `go list -deps -test`.
type Package struct {
	ID         string            `json:"ImportPath"`
	Name       string            `json:"Name,omitzero"`
	Dir        string            `json:"Dir,omitzero"`
	ForTest    string            `json:"ForTest,omitzero"`
	Standard   bool              `json:"Standard,omitzero"`
	DepOnly    bool              `json:"DepOnly,omitzero"`
	Module     *Module           `json:"Module,omitzero"`
	Imports    []string          `json:"Imports,omitzero"`
	ImportMap  map[string]string `json:"ImportMap,omitzero"`
	Incomplete bool              `json:"Incomplete,omitzero"`
	Error      *PkgError         `json:"Error,omitzero"`
	DepsErrors []*PkgError       `json:"DepsErrors,omitzero"`

	GoFiles        []string `json:"GoFiles,omitzero"`
	CgoFiles       []string `json:"CgoFiles,omitzero"`
	TestGoFiles    []string `json:"TestGoFiles,omitzero"`
	XTestGoFiles   []string `json:"XTestGoFiles,omitzero"`
	IgnoredGoFiles []string `json:"IgnoredGoFiles,omitzero"`
	SFiles         []string `json:"SFiles,omitzero"`
	CFiles         []string `json:"CFiles,omitzero"`
	CXXFiles       []string `json:"CXXFiles,omitzero"`
	SysoFiles      []string `json:"SysoFiles,omitzero"`
	SwigFiles      []string `json:"SwigFiles,omitzero"`

	EmbedFiles      []string `json:"EmbedFiles,omitzero"`
	TestEmbedFiles  []string `json:"TestEmbedFiles,omitzero"`
	XTestEmbedFiles []string `json:"XTestEmbedFiles,omitzero"`
}

// Path is the import path without the test-variant suffix.
func (p *Package) Path() string {
	if i := strings.Index(p.ID, " ["); i >= 0 {
		return p.ID[:i]
	}
	return p.ID
}

// IsTestMain reports whether p is the generated main package of a test binary.
func (p *Package) IsTestMain() bool {
	return p.Name == "main" && p.ForTest == "" && strings.HasSuffix(p.ID, ".test")
}

// IsInternalTest reports whether p is a package compiled together with its
// own _test.go files.
func (p *Package) IsInternalTest() bool {
	return p.ForTest != "" && p.Path() == p.ForTest
}

// IsExternalTest reports whether p is the package_test half of a test binary.
func (p *Package) IsExternalTest() bool {
	return p.ForTest != "" && p.Path() == p.ForTest+"_test"
}

// IsRecompiled reports whether p is a dependency rebuilt for one test binary
// because it imports the package under test.
func (p *Package) IsRecompiled() bool {
	return p.ForTest != "" && !p.IsInternalTest() && !p.IsExternalTest()
}

// SourceFiles returns the absolute paths of the Go files compiled into p.
func (p *Package) SourceFiles() []string {
	// For a test variant the go command already lists the test files in
	// GoFiles, so TestGoFiles and XTestGoFiles are not added.
	names := slices.Concat(p.GoFiles, p.CgoFiles)
	out := make([]string, len(names))
	for i, n := range names {
		if filepath.IsAbs(n) {
			out[i] = n
		} else {
			out[i] = filepath.Join(p.Dir, n)
		}
	}
	return out
}

// HasNonGoCode reports whether p links code the analyser cannot read.
func (p *Package) HasNonGoCode() bool {
	return len(p.CgoFiles)+len(p.SFiles)+len(p.CFiles)+len(p.CXXFiles)+len(p.SysoFiles)+len(p.SwigFiles) > 0
}

// Graph is the package graph of one workspace at one revision.
type Graph struct {
	Dir       string
	GoVersion string
	Packages  map[string]*Package
	// Order lists package IDs with dependencies before their importers.
	Order []string
}

// Options configure Load.
type Options struct {
	Dir        string
	BuildFlags []string
	Patterns   []string
	Env        []string
}

const listFields = "ImportPath,Name,Dir,ForTest,Standard,DepOnly,Module,Imports,ImportMap,Incomplete,Error,DepsErrors," +
	"GoFiles,CgoFiles,TestGoFiles,XTestGoFiles,IgnoredGoFiles,SFiles,CFiles,CXXFiles,SysoFiles,SwigFiles," +
	"EmbedFiles,TestEmbedFiles,XTestEmbedFiles"

// Load runs `go list` and returns the graph. It fails when the go command
// reports any package error, because a partial graph cannot prove what a
// change reaches.
func Load(opts Options) (*Graph, error) {
	patterns := opts.Patterns
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	args := slices.Concat([]string{"list", "-e", "-deps", "-test", "-json=" + listFields}, opts.BuildFlags, []string{"--"}, patterns)
	cmd := exec.Command("go", args...)
	cmd.Dir = opts.Dir
	cmd.Env = append(os.Environ(), opts.Env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list in %s: %w: %s", opts.Dir, err, firstLines(stderr.String(), 5))
	}

	g := &Graph{Dir: opts.Dir, Packages: make(map[string]*Package)}
	dec := jsontext.NewDecoder(bytes.NewReader(out))
	for {
		p := new(Package)
		if err := json.UnmarshalDecode(dec, p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		if p.Error != nil {
			return nil, fmt.Errorf("go list: %s: %s", p.ID, firstLines(p.Error.Err, 3))
		}
		if p.Incomplete {
			msg := "incomplete"
			if len(p.DepsErrors) > 0 {
				msg = firstLines(p.DepsErrors[0].Err, 3)
			}
			return nil, fmt.Errorf("go list: %s: %s", p.ID, msg)
		}
		if _, dup := g.Packages[p.ID]; dup {
			continue
		}
		g.Packages[p.ID] = p
		g.Order = append(g.Order, p.ID)
	}
	if len(g.Packages) == 0 {
		return nil, fmt.Errorf("go list in %s matched no packages", opts.Dir)
	}

	ver := exec.Command("go", "env", "GOVERSION")
	ver.Dir = opts.Dir
	ver.Env = cmd.Env
	v, err := ver.Output()
	if err != nil {
		return nil, fmt.Errorf("go env GOVERSION: %w", err)
	}
	g.GoVersion = strings.TrimSpace(string(v))
	return g, nil
}

// Resolve maps an import path written in a source file of p to the ID of the
// package it refers to.
func (p *Package) Resolve(importPath string) string {
	if id, ok := p.ImportMap[importPath]; ok {
		return id
	}
	return importPath
}

// Indexed reports whether the analyser reads the function bodies of p. Those
// are the packages of the main modules; everything else is treated as code
// that can call back into anything it is handed.
func (p *Package) Indexed() bool {
	return !p.Standard && p.Module != nil && p.Module.Main && !p.IsTestMain()
}

// TestBinaries returns the test-main packages keyed by the import path of the
// package under test.
func (g *Graph) TestBinaries() map[string]*Package {
	out := make(map[string]*Package)
	for _, p := range g.Packages {
		if p.IsTestMain() {
			out[strings.TrimSuffix(p.ID, ".test")] = p
		}
	}
	return out
}

// Closure returns the IDs reachable from root through imports, root included.
func (g *Graph) Closure(root string) map[string]bool {
	seen := map[string]bool{}
	stack := []string{root}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		if p := g.Packages[id]; p != nil {
			stack = append(stack, p.Imports...)
		}
	}
	return seen
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = append(lines[:n], "...")
	}
	return strings.Join(lines, "; ")
}
