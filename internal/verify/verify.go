//go:build go1.27

// Package verify checks the reference graph against what tests execute.
//
// Selection is only safe if every function a test runs is reachable from
// that test in the graph. Coverage profiles record which functions each test
// ran, so running tests one at a time under coverage turns that claim into
// something that can be observed to hold or fail.
package verify

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ivanvanderbyl/gotia/internal/facts"
	"github.com/ivanvanderbyl/gotia/internal/impact"
	"github.com/ivanvanderbyl/gotia/internal/index"
	"github.com/ivanvanderbyl/gotia/internal/meta"
)

// Options configure Run.
type Options struct {
	Dir        string
	Patterns   []string
	BuildFlags []string
	Cache      index.Cache
	// Timeout bounds each test run.
	Timeout time.Duration
	// MaxTests bounds the number of test runs per package. 0 means no bound.
	MaxTests int
	Log      io.Writer
}

// Violation is a function that a test executed although the graph says the
// test does not depend on it.
type Violation struct {
	Package string `json:"package"`
	Test    string `json:"test"`
	Decl    string `json:"declaration"`
	File    string `json:"file"`
	Line    int    `json:"line"`
}

// Report is the outcome of Run.
type Report struct {
	Packages int `json:"packages"`
	// Runs counts the test runs that produced a coverage profile, and
	// Skipped the ones that did not.
	Runs    int `json:"runs"`
	Skipped int `json:"skipped"`
	// Checked counts the (test, executed function) pairs compared.
	Checked    int         `json:"checked"`
	Violations []Violation `json:"violations"`
}

type span struct {
	line, end int
	node      string
}

// Run executes the tests of the matched packages one at a time under
// coverage and reports every executed function the graph does not connect
// to its test.
func Run(opts Options) (*Report, error) {
	if opts.Timeout == 0 {
		opts.Timeout = 2 * time.Minute
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	g, err := meta.Load(meta.Options{Dir: opts.Dir, BuildFlags: opts.BuildFlags, Patterns: opts.Patterns})
	if err != nil {
		return nil, err
	}
	idx, err := index.Build(g, opts.Cache, opts.BuildFlags)
	if err != nil {
		return nil, err
	}
	graph := impact.New(idx.Packages)

	// Coverage profiles name a file as import path plus base name.
	spans := map[string][]span{}
	modules := map[string]bool{}
	for pkgPath, fp := range idx.Packages {
		for _, d := range fp.Decls {
			if d.File == "" || d.Test {
				continue
			}
			file := pkgPath + "/" + d.File
			spans[file] = append(spans[file], span{d.Line, d.End, facts.DeclNode(pkgPath, d.Key)})
		}
	}
	for _, p := range g.Packages {
		if p.Indexed() {
			modules[p.Module.Path+"/..."] = true
		}
	}
	coverpkg := strings.Join(slices.Sorted(func(yield func(string) bool) {
		for m := range modules {
			if !yield(m) {
				return
			}
		}
	}), ",")

	tmp, err := os.MkdirTemp("", "gotia-verify-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	rep := &Report{Violations: []Violation{}}
	bins := g.TestBinaries()
	pkgs := make([]string, 0, len(bins))
	for pkg, bin := range bins {
		if !bin.DepOnly {
			pkgs = append(pkgs, pkg)
		}
	}
	slices.Sort(pkgs)
	for i, pkg := range pkgs {
		bin := bins[pkg]
		var linked []string
		var roots []string
		var dir string
		for id := range g.Closure(bin.ID) {
			p := g.Packages[id]
			if p == nil || !p.Indexed() {
				continue
			}
			if p.Path() == pkg {
				dir = p.Dir
			}
			if !slices.Contains(linked, p.Path()) {
				linked = append(linked, p.Path())
				roots = append(roots, p.Path()+facts.InitSuffix)
			}
		}
		roots = append(roots, pkg+facts.TestInitSuffix, pkg+"_test"+facts.TestInitSuffix)
		scope := graph.Scope(linked, pkg, pkg+"_test")

		type run struct {
			name    string
			pattern string
			start   []string
			skip    []string
		}
		var runs []run
		for _, path := range []string{pkg, pkg + "_test"} {
			fp := idx.Packages[path]
			if fp == nil {
				continue
			}
			for _, t := range fp.Tests {
				node := facts.DeclNode(path, t.Name)
				if t.Kind == 'M' {
					roots = append(roots, node)
					continue
				}
				if len(t.Suites) == 0 {
					runs = append(runs, run{t.Name, "^" + t.Name + "$", []string{node}, nil})
					continue
				}
				var skip []string
				for _, s := range t.Suites {
					skip = append(skip, facts.SuitePrefix+s.Type)
				}
				for _, s := range t.Suites {
					for _, m := range s.Methods {
						if m.Node == "" {
							continue
						}
						runs = append(runs, run{t.Name + "/" + m.Name, "^" + t.Name + "$/^" + m.Name + "$", []string{node, m.Node}, skip})
					}
				}
			}
		}
		if len(runs) == 0 || dir == "" {
			continue
		}
		slices.SortFunc(runs, func(a, b run) int { return strings.Compare(a.name, b.name) })
		if opts.MaxTests > 0 && len(runs) > opts.MaxTests {
			// Keep an evenly spread sample.
			step := float64(len(runs)) / float64(opts.MaxTests)
			sample := make([]run, 0, opts.MaxTests)
			for k := range opts.MaxTests {
				sample = append(sample, runs[int(float64(k)*step)])
			}
			runs = sample
		}

		exe := filepath.Join(tmp, fmt.Sprintf("t%d.test", i))
		args := slices.Concat([]string{"test", "-c", "-cover", "-covermode=set", "-coverpkg=" + coverpkg, "-o", exe}, opts.BuildFlags, []string{pkg})
		build := exec.Command("go", args...)
		build.Dir = opts.Dir
		if out, err := build.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("build %s with coverage: %w: %s", pkg, err, lastLines(string(out), 5))
		}
		if _, err := os.Stat(exe); err != nil {
			continue // no test files after all
		}
		rep.Packages++
		violationsBefore := len(rep.Violations)
		for _, r := range runs {
			profile := filepath.Join(tmp, "cover.out")
			os.Remove(profile)
			ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
			cmd := exec.CommandContext(ctx, exe, "-test.run="+r.pattern, "-test.count=1", "-test.coverprofile="+profile)
			cmd.Dir = dir
			_ = cmd.Run() // a failing test still shows what it executed
			cancel()
			data, err := os.ReadFile(profile)
			if err != nil {
				rep.Skipped++
				continue
			}
			rep.Runs++
			executed := executedNodes(data, spans)
			allowed := graph.Forward(slices.Concat(r.start, roots), scope, r.skip)
			for node, at := range executed {
				rep.Checked++
				if !allowed[node] {
					rep.Violations = append(rep.Violations, Violation{Package: pkg, Test: r.name, Decl: node, File: at.file, Line: at.line})
				}
			}
		}
		os.Remove(exe)
		fmt.Fprintf(opts.Log, "gotia verify: %s: %d runs, %d violations\n", pkg, len(runs), len(rep.Violations)-violationsBefore)
	}
	slices.SortFunc(rep.Violations, func(a, b Violation) int {
		return strings.Compare(a.Package+a.Test+a.Decl, b.Package+b.Test+b.Decl)
	})
	return rep, nil
}

type position struct {
	file string
	line int
}

// executedNodes returns the declarations with at least one executed block.
func executedNodes(profile []byte, spans map[string][]span) map[string]position {
	out := map[string]position{}
	sc := bufio.NewScanner(bytes.NewReader(profile))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		// file.go:12.34,15.2 3 1
		line := sc.Text()
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] == "0" {
			continue
		}
		colon := strings.LastIndexByte(fields[0], ':')
		if colon < 0 {
			continue
		}
		file := fields[0][:colon]
		startLine, _, _ := strings.Cut(fields[0][colon+1:], ".")
		n, err := strconv.Atoi(startLine)
		if err != nil {
			continue
		}
		for _, s := range spans[file] {
			if n >= s.line && n <= s.end {
				if _, ok := out[s.node]; !ok {
					out[s.node] = position{path.Base(file), n}
				}
				break
			}
		}
	}
	return out
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
