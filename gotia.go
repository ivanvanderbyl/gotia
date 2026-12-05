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

	"github.com/ivanvanderbyl/gotia/internal/changes"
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
	Config        = plan.Config
	MapRule       = plan.MapRule
)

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
	return plan.Build(plan.Options{Source: src, Dir: dir, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags, Config: cfg, Cache: cache})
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
