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
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ivanvanderbyl/gotia/internal/changes"
	"github.com/ivanvanderbyl/gotia/internal/index"
	"github.com/ivanvanderbyl/gotia/internal/plan"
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

	var cache index.Cache
	if !opts.NoCache {
		cacheDir := opts.CacheDir
		if cacheDir == "" {
			cmd := exec.Command("go", "env", "GOCACHE")
			cmd.Dir = dir
			out, err := cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("go env GOCACHE: %w", err)
			}
			if gocache := strings.TrimSpace(string(out)); gocache != "" && gocache != "off" {
				cacheDir = index.DefaultCacheDir(gocache)
			}
		}
		if cacheDir != "" {
			cache = index.DiskCache{Dir: cacheDir}
		}
	}
	return plan.Build(plan.Options{Source: src, Dir: dir, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags, Config: cfg, Cache: cache})
}
