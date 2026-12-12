//go:build go1.27

// Package gotia selects the Go tests a change can affect.
//
// The selection is conservative: a test is left out only when the analysis
// can show that no code it runs, no file it is known to read and no
// dependency it links has changed. Whatever the analysis cannot read makes
// it select more, up to the full suite.
package gotia

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ivanvanderbyl/gotia/internal/audit"
	"github.com/ivanvanderbyl/gotia/internal/changes"
	"github.com/ivanvanderbyl/gotia/internal/explain"
	"github.com/ivanvanderbyl/gotia/internal/index"
	"github.com/ivanvanderbyl/gotia/internal/plan"
	"github.com/ivanvanderbyl/gotia/internal/verify"
)

type (
	Plan          = plan.Plan
	FullSuite     = plan.FullSuite
	PackagePlan   = plan.PackagePlan
	TestSelection = plan.TestSelection
	FileChange    = plan.FileChange
	ChangedDecl   = plan.ChangedDecl
	Stats         = plan.Stats
	Report        = plan.Report
	Config        = plan.Config
	MapRule       = plan.MapRule
)

// ShardCount returns how many shards to split a number of candidate
// packages across: one for every size packages or part of that, and at most
// the limit.
func ShardCount(candidates, limit, size int) int { return plan.ShardCount(candidates, limit, size) }

// Deal splits the candidates across n shards by dealing them in turn.
func Deal(candidates []string, n int) [][]string { return plan.Deal(candidates, n) }

// Options configure BuildPlan.
type Options struct {
	// Dir is a directory inside the checkout to analyse. The go command
	// runs there, so it decides what Patterns mean. Default: ".".
	Dir string
	// Base is the git revision to compare the working tree with.
	Base string
	// ExactBase compares with Base itself. By default the comparison starts
	// at the merge base of Base and HEAD, which is what a pull request
	// changes.
	ExactBase bool
	// Since is a git revision later than Base at which the tests that the
	// change affects passed, such as the commit of the last passing CI run
	// of a pull request. The plan then selects only the tests that the
	// change since Base and the change since Since can both affect. If
	// Since cannot be compared, the plan covers the whole change and its
	// Since field says why.
	Since string
	// BaseDir and HeadDir compare two directory trees without git.
	BaseDir, HeadDir string
	// Patterns are the packages whose tests are candidates. Default: ./...
	Patterns   []string
	BuildFlags []string
	// ConfigFile overrides the .gotia.json at the root of the tree.
	ConfigFile string
	// CacheDir overrides the gotia directory inside the Go build cache.
	CacheDir string
	NoCache  bool
}

// BuildPlan analyses a change. When it returns an error the change was not
// analysed and every test must run.
func BuildPlan(opts Options) (*Plan, error) {
	var src changes.Source
	dir := opts.Dir
	switch {
	case opts.Since != "" && (opts.Base == "" || opts.BaseDir != "" || opts.HeadDir != ""):
		return nil, errors.New("Since needs Base, and does not work with BaseDir and HeadDir")
	case opts.BaseDir != "" && opts.HeadDir != "":
		base, err := filepath.Abs(opts.BaseDir)
		if err != nil {
			return nil, err
		}
		head, err := filepath.Abs(opts.HeadDir)
		if err != nil {
			return nil, err
		}
		src, dir = &changes.Dirs{Base: base, Head: head}, head
	case opts.BaseDir != "" || opts.HeadDir != "":
		return nil, errors.New("BaseDir and HeadDir go together")
	case opts.Base == "":
		return nil, errors.New("no base revision")
	default:
		if dir == "" {
			dir = "."
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		dir = abs
		git := &changes.Git{Dir: dir, Base: opts.Base, MergeBase: !opts.ExactBase}
		if err := git.Resolve(); err != nil {
			return nil, err
		}
		src = git
	}

	configFile := opts.ConfigFile
	if configFile == "" {
		configFile = filepath.Join(src.Root(), plan.ConfigName)
	}
	cfg, err := plan.LoadConfig(configFile)
	if err != nil {
		return nil, err
	}

	cache, err := openCache(dir, opts.CacheDir, opts.NoCache)
	if err != nil {
		return nil, err
	}
	popts := plan.Options{Source: src, Dir: dir, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags, Config: cfg, Cache: cache, Head: &plan.Head{}}
	p, err := plan.Build(popts)
	if err != nil || opts.Since == "" || !p.Runs() {
		// A plan that runs nothing has nothing to narrow.
		return p, err
	}
	// Whatever stops the second comparison leaves the plan of the whole
	// change, which runs more tests and never fewer.
	since := &changes.Git{Dir: dir, Base: opts.Since}
	if err := since.Resolve(); err != nil {
		p.Since = &plan.Since{Revision: opts.Since, Skipped: err.Error()}
		return p, nil
	}
	popts.Source = since
	sp, err := plan.Build(popts)
	if err != nil {
		revision, _ := since.Describe()
		p.Since = &plan.Since{Revision: revision, Skipped: err.Error()}
		return p, nil
	}
	return plan.Narrow(p, sp), nil
}

// ConfigFile is a config file opened for editing. AddFull, AddIgnore, AddMap
// and Remove change it, and Save writes it.
type ConfigFile struct {
	*Config
	// Path is the file. It need not exist until Save writes it.
	Path string

	root, dir string
}

// OpenConfig reads the config of the checkout that contains dir. It reads
// file, or the .gotia.json at the root of the checkout when file is empty.
// A missing file is an empty config.
func OpenConfig(dir, file string) (*ConfigFile, error) {
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	// Git prints the root with symbolic links resolved, so the directory
	// that paths are relative to is resolved the same way.
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	root, err := changes.Root(abs)
	if err != nil {
		return nil, err
	}
	if file == "" {
		file = filepath.Join(root, plan.ConfigName)
	}
	cfg, err := plan.LoadConfig(file)
	if err != nil {
		return nil, err
	}
	return &ConfigFile{Config: cfg, Path: file, root: root, dir: abs}, nil
}

// Pattern turns a path into the pattern that matches only that file or
// directory. The path is relative to the directory given to OpenConfig. An
// argument with *, ? or [ is a pattern already and is returned as written.
func (f *ConfigFile) Pattern(arg string) (string, error) {
	return plan.PatternFor(f.root, f.dir, arg)
}

// Save writes the config to Path.
func (f *ConfigFile) Save() error {
	return f.Write(f.Path)
}

func openCache(dir, cacheDir string, disabled bool) (index.Cache, error) {
	if disabled {
		return nil, nil
	}
	if cacheDir == "" {
		cmd := exec.Command("go", "env", "GOCACHE")
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go env GOCACHE: %w", err)
		}
		gocache := strings.TrimSpace(string(out))
		if gocache == "" || gocache == "off" {
			return nil, nil
		}
		cacheDir = index.DefaultCacheDir(gocache)
	}
	return index.DiskCache{Dir: cacheDir}, nil
}

type (
	VerifyReport    = verify.Report
	VerifyViolation = verify.Violation
)

// VerifyOptions configure Verify.
type VerifyOptions struct {
	Dir        string
	Patterns   []string
	BuildFlags []string
	CacheDir   string
	NoCache    bool
	// Timeout bounds each test run. Default: two minutes.
	Timeout time.Duration
	// MaxTests bounds the test runs per package. 0 means every test.
	MaxTests int
	// Log receives one progress line per package.
	Log io.Writer
}

// Verify runs the tests of the matched packages one at a time under
// coverage and reports every function a test executed that the reference
// graph does not connect to that test. A violation means selection could
// leave out a test that a change affects.
func Verify(opts VerifyOptions) (*VerifyReport, error) {
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	cache, err := openCache(dir, opts.CacheDir, opts.NoCache)
	if err != nil {
		return nil, err
	}
	return verify.Run(verify.Options{Dir: dir, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags, Cache: cache,
		Timeout: opts.Timeout, MaxTests: opts.MaxTests, Log: opts.Log})
}

type (
	Explanation = explain.Report
	ExplainGap  = explain.Gap
)

// ExplainOptions configure Explain.
type ExplainOptions struct {
	Dir        string
	Patterns   []string
	BuildFlags []string
	CacheDir   string
	NoCache    bool
	// File and Line name a position inside the function to explain. File is
	// absolute or relative to Dir.
	File string
	Line int
	// Timeout bounds each test run. Default: two minutes.
	Timeout time.Duration
	// MaxTests bounds the number of tests run, and MaxPackages the number
	// of test binaries built to run them. The function's own package comes
	// first, then the tests with the shortest chain of references to it.
	// 0 means no bound.
	MaxTests    int
	MaxPackages int
	// Mutate also inverts each condition of the function in turn and
	// reruns the tests that evaluate it, to see whether one notices.
	Mutate bool
	// Log receives one progress line per test run.
	Log io.Writer
}

// Explain runs the tests that depend on one function against a copy of it
// with probes written in, and reports which branches and condition outcomes
// the tests exercise and which they miss. The working tree is not modified.
func Explain(opts ExplainOptions) (*Explanation, error) {
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	cache, err := openCache(dir, opts.CacheDir, opts.NoCache)
	if err != nil {
		return nil, err
	}
	return explain.Run(explain.Options{Dir: dir, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags, Cache: cache,
		File: opts.File, Line: opts.Line, Timeout: opts.Timeout, MaxTests: opts.MaxTests, MaxPackages: opts.MaxPackages, Mutate: opts.Mutate, Log: opts.Log})
}

type (
	AuditReport  = audit.Report
	AuditFailure = audit.Failure
)

// Audit reads the `go test -json` output of a run of every test and reports
// the failures that plan would not have run. Use it to try selection on a
// repository while the full suite still decides the build.
func Audit(plan *Plan, events io.Reader) (*AuditReport, error) {
	return audit.Run(plan, events)
}

// Redundancy contains the observed evidence for the tests in each package.
type Redundancy = explain.Redundancy

// RedundantOptions configure Redundant. Base restricts the comparison to
// packages selected by BuildPlan. Every case in those packages is a peer.
type RedundantOptions struct {
	Options
	MaxTests int // maximum leaf cases per package, zero for all
	Timeout  time.Duration
	Mutate   bool
	Timings  bool // report measured costs and weight the suggested cover by them
	Log      io.Writer
}

// Redundant compares isolated test cases without changing test selection.
func Redundant(opts RedundantOptions) (*Redundancy, error) {
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if opts.Since != "" || opts.BaseDir != "" || opts.HeadDir != "" {
		return nil, errors.New("redundant supports a cumulative git base only")
	}
	var selection *Plan
	if opts.Base != "" {
		selection, err = BuildPlan(opts.Options)
		if err != nil {
			return nil, err
		}
	}
	return explain.Redundant(explain.RedundantOptions{
		Dir: abs, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags, Plan: selection,
		MaxTests: opts.MaxTests, Timeout: opts.Timeout, Mutate: opts.Mutate,
		Timings: opts.Timings, Log: opts.Log,
	})
}
