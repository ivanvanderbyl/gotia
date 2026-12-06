//go:build go1.27

package plan

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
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
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &c, nil
}

// check reports the first rule that LoadConfig would refuse.
func (c *Config) check() error {
	for _, pat := range slices.Concat(c.Full, c.Ignore) {
		if err := checkPattern(pat); err != nil {
			return err
		}
	}
	for _, m := range c.Map {
		if len(m.Paths) == 0 || len(m.Packages) == 0 {
			return errors.New("a map rule needs paths and packages")
		}
		for _, pat := range m.Paths {
			if err := checkPattern(pat); err != nil {
				return err
			}
		}
	}
	return nil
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
//
// As in a .gitignore file, a pattern of the first or the last kind that
// matches a directory matches every file under it, so "docs/*" covers
// docs/guide/intro.md.
func matchPattern(pat, file string) bool {
	segs := strings.Split(file, "/")
	if dir, ok := strings.CutSuffix(pat, "/"); ok {
		dir = strings.TrimPrefix(dir, "/")
		// The name as written comes first, so that a directory whose own
		// name has a wildcard character still matches.
		return strings.HasPrefix(file, strings.TrimPrefix(pat, "/")) ||
			matchSegments(strings.Split(dir, "/"), segs[:len(segs)-1])
	}
	if !strings.Contains(pat, "/") {
		ok, _ := path.Match(pat, path.Base(file))
		return ok
	}
	return matchSegments(strings.Split(strings.TrimPrefix(pat, "/"), "/"), segs)
}

// matchSegments reports whether the pattern matches the path, or a
// directory above it.
func matchSegments(pat, file []string) bool {
	if len(pat) == 0 {
		// The whole pattern matched the segments so far. Any that remain
		// are inside the directory it matched.
		return true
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
// itself, the attributes that git gives to paths, and the guidance that
// repositories keep for coding agents. A full or map rule of the config that
// matches such a file takes precedence.
var builtinIgnore = []string{"/" + ConfigName, ".gitattributes", ".agents/", "AGENTS.md", "CLAUDE.md"}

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

// PatternFor turns an argument of 'gotia config' into a pattern.
//
// An argument with *, ? or [ is a pattern already and is kept as written.
// Any other argument names a file or a directory, relative to dir, and
// becomes the pattern that matches only it: its path relative to root, with
// a trailing slash for a directory and a leading slash for a name at the
// root. Without that slash the name would match in every directory, and an
// ignore rule would then cover files the caller did not name.
func PatternFor(root, dir, arg string) (string, error) {
	if arg == "" {
		return "", errors.New("empty pattern")
	}
	file := arg
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	// A symbolic link to a directory is a file to git, so it is not
	// followed here either.
	info, statErr := os.Lstat(file)
	if strings.ContainsAny(arg, "*?[") {
		if statErr == nil {
			return "", fmt.Errorf("%q names a file, but *, ? and [ in a pattern do not match themselves; add a pattern that escapes them with a backslash to the config by hand", arg)
		}
		return arg, checkPattern(arg)
	}
	rel, err := filepath.Rel(root, file)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	switch {
	case rel == ".":
		return "", fmt.Errorf("%q is the root of the repository", arg)
	case rel == ".." || strings.HasPrefix(rel, "../"):
		return "", fmt.Errorf("%q is outside the repository at %s", arg, root)
	case statErr == nil && info.IsDir(), os.IsPathSeparator(arg[len(arg)-1]):
		return rel + "/", nil
	case !strings.Contains(rel, "/"):
		return "/" + rel, nil
	}
	return rel, nil
}

// A pattern has one meaning. Each of AddFull, AddIgnore and AddMap takes the
// pattern out of the other kinds of rule first, because the kinds are
// checked in a fixed order and the earlier one would hide the new rule.

// AddFull makes a change to a matching file select the full suite.
func (c *Config) AddFull(pat string) {
	c.drop(pat, false, true, true)
	if !slices.Contains(c.Full, pat) {
		c.Full = append(c.Full, pat)
	}
}

// AddIgnore says that no test reads a matching file.
func (c *Config) AddIgnore(pat string) {
	c.drop(pat, true, false, true)
	if !slices.Contains(c.Ignore, pat) {
		c.Ignore = append(c.Ignore, pat)
	}
}

// AddMap says that the tests of the packages read a matching file. The
// pattern joins the rule that names the same packages, if there is one, and
// stays in the rules for other packages.
func (c *Config) AddMap(pat string, packages []string) {
	c.drop(pat, true, true, false)
	want := slices.Sorted(slices.Values(packages))
	for i, m := range c.Map {
		if slices.Equal(slices.Sorted(slices.Values(m.Packages)), want) {
			if !slices.Contains(m.Paths, pat) {
				c.Map[i].Paths = append(m.Paths, pat)
			}
			return
		}
	}
	c.Map = append(c.Map, MapRule{Paths: []string{pat}, Packages: packages})
}

// Remove takes a pattern out of every rule.
func (c *Config) Remove(pat string) {
	c.drop(pat, true, true, true)
}

// drop takes a pattern out of the chosen kinds of rule. A map rule left
// without paths goes too, because LoadConfig refuses one.
func (c *Config) drop(pat string, full, ignore, mapped bool) {
	without := func(pats []string) []string {
		pats = slices.DeleteFunc(pats, func(p string) bool { return p == pat })
		if len(pats) == 0 {
			// An empty list is left out of the file.
			return nil
		}
		return pats
	}
	if full {
		c.Full = without(c.Full)
	}
	if ignore {
		c.Ignore = without(c.Ignore)
	}
	if mapped {
		for i := range c.Map {
			c.Map[i].Paths = without(c.Map[i].Paths)
		}
		c.Map = slices.DeleteFunc(c.Map, func(m MapRule) bool { return len(m.Paths) == 0 })
		if len(c.Map) == 0 {
			c.Map = nil
		}
	}
}

// Write writes the config to a file that LoadConfig can read.
func (c *Config) Write(file string) error {
	if err := c.check(); err != nil {
		return err
	}
	data, err := json.Marshal(c, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	return os.WriteFile(file, append(data, '\n'), 0o644)
}
