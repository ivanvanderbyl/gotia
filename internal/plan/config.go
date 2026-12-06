//go:build go1.27

package plan

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

// ConfigName is the file looked up at the root of the tree.
const ConfigName = ".gotia.json"

// Config says what a change to a file that is not Go source means. Without
// a rule, such a file affects the package whose directory contains it, and
// a file outside every package directory selects the full suite.
type Config struct {
	// Full lists files that change how every test runs. It is checked
	// first.
	Full []string `json:"full,omitzero"`
	// Ignore lists files no test reads.
	Ignore []string `json:"ignore,omitzero"`
	// Map lists files read by the tests of particular packages.
	Map []MapRule `json:"map,omitzero"`
}

// MapRule assigns files to the packages that read them.
type MapRule struct {
	Paths    []string `json:"paths"`
	Packages []string `json:"packages"`
}

// LoadConfig reads a config file. A missing file is an empty config.
func LoadConfig(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(data, &c, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	for _, pat := range slices.Concat(c.Full, c.Ignore) {
		if err := checkPattern(pat); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	for _, m := range c.Map {
		if len(m.Paths) == 0 || len(m.Packages) == 0 {
			return nil, fmt.Errorf("%s: a map rule needs paths and packages", file)
		}
		for _, pat := range m.Paths {
			if err := checkPattern(pat); err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
		}
	}
	return &c, nil
}

func checkPattern(pat string) error {
	if pat == "" {
		return errors.New("empty pattern")
	}
	for seg := range strings.SplitSeq(strings.Trim(pat, "/"), "/") {
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("pattern %q: %w", pat, err)
		}
	}
	return nil
}

// matchPattern reports whether a slash-separated path relative to the root
// matches a pattern:
//
//   - "dir/" matches everything under dir.
//   - A pattern without a slash matches the file name in any directory.
//   - Any other pattern is matched one path segment at a time with
//     path.Match, and a "**" segment matches any number of directories. A
//     leading slash anchors a single name to the root: "/README.md".
func matchPattern(pat, file string) bool {
	if strings.HasSuffix(pat, "/") {
		return strings.HasPrefix(file, strings.TrimPrefix(pat, "/"))
	}
	if !strings.Contains(pat, "/") {
		ok, _ := path.Match(pat, path.Base(file))
		return ok
	}
	return matchSegments(strings.Split(strings.TrimPrefix(pat, "/"), "/"), strings.Split(file, "/"))
}

func matchSegments(pat, file []string) bool {
	if len(pat) == 0 {
		return len(file) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(file); i++ {
			if matchSegments(pat[1:], file[i:]) {
				return true
			}
		}
		return false
	}
	if len(file) == 0 {
		return false
	}
	if ok, _ := path.Match(pat[0], file[0]); !ok {
		return false
	}
	return matchSegments(pat[1:], file[1:])
}

func (c *Config) full(file string) bool {
	return slices.ContainsFunc(c.Full, func(pat string) bool { return matchPattern(pat, file) })
}

func (c *Config) ignored(file string) bool {
	for _, pat := range c.Ignore {
		if matchPattern(pat, file) {
			return true
		}
	}
	return false
}

// builtinIgnore lists files that no test is taken to read: the config
// itself and the guidance that repositories keep for coding agents. A full
// or map rule of the config that matches such a file takes precedence.
var builtinIgnore = []string{"/" + ConfigName, ".agents/", "AGENTS.md", "CLAUDE.md"}

func builtinIgnored(file string) bool {
	return slices.ContainsFunc(builtinIgnore, func(pat string) bool { return matchPattern(pat, file) })
}

func (c *Config) mapped(file string) []string {
	var out []string
	for _, m := range c.Map {
		for _, pat := range m.Paths {
			if matchPattern(pat, file) {
				out = append(out, m.Packages...)
				break
			}
		}
	}
	return out
}
