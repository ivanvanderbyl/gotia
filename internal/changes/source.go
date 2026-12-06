//go:build go1.27

package changes

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// File is one path that differs between the base and the head.
type File struct {
	// Path is relative to the root of the tree, with forward slashes.
	Path string
	// Base and Head are the contents. A nil slice with the matching Exists
	// flag unset means the file is absent on that side.
	Base, Head             []byte
	BaseExists, HeadExists bool
}

// Source lists the files that differ and can produce the base tree.
type Source interface {
	// Root is the absolute path of the head tree.
	Root() string
	Files() ([]File, error)
	// BaseTree returns a directory holding the base tree and a function
	// that releases it.
	BaseTree() (dir string, release func(), err error)
	// Describe names the two sides for reports.
	Describe() (base, head string)
}

// Git compares a commit with the working tree of a checkout. The head is the
// files on disk, because that is what the go command will compile.
type Git struct {
	Dir string
	// Base is any revision. With MergeBase set the comparison starts at the
	// merge base of Base and HEAD, which is what a pull request changes.
	Base      string
	MergeBase bool

	root, baseSHA string
}

func (g *Git) git(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = g.Dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Root finds the root of the checkout that contains dir.
func Root(dir string) (string, error) {
	top, err := (&Git{Dir: dir}).git("rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(top)), nil
}

// Resolve finds the repository root and the base commit.
func (g *Git) Resolve() error {
	if g.root != "" {
		return nil
	}
	top, err := g.git("rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	root := strings.TrimSpace(string(top))
	rev := g.Base
	if g.MergeBase {
		mb, err := g.git("merge-base", "--", g.Base, "HEAD")
		if err != nil {
			return err
		}
		rev = strings.TrimSpace(string(mb))
	}
	sha, err := g.git("rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return err
	}
	g.root, g.baseSHA = root, strings.TrimSpace(string(sha))
	return nil
}

func (g *Git) Root() string { return g.root }

func (g *Git) Describe() (string, string) {
	head := "working tree"
	if sha, err := g.git("rev-parse", "HEAD"); err == nil {
		head = strings.TrimSpace(string(sha))
		if st, err := g.git("status", "--porcelain"); err == nil && len(st) > 0 {
			head += " + uncommitted changes"
		}
	}
	return g.baseSHA, head
}

func (g *Git) Files() ([]File, error) {
	if err := g.Resolve(); err != nil {
		return nil, err
	}
	// Tracked files that differ from the base, committed or not.
	diff, err := g.git("-C", g.root, "diff", "--name-only", "-z", "--no-renames", g.baseSHA, "--")
	if err != nil {
		return nil, err
	}
	// New files that have not been added yet are compiled too.
	untracked, err := g.git("-C", g.root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	names := slices.Concat(splitZ(diff), splitZ(untracked))
	slices.Sort(names)
	names = slices.Compact(names)

	inBase := map[string]bool{}
	if len(names) > 0 {
		tree, err := g.git("-C", g.root, "ls-tree", "-r", "-z", "--name-only", g.baseSHA)
		if err != nil {
			return nil, err
		}
		for _, n := range splitZ(tree) {
			inBase[n] = true
		}
	}

	files := make([]File, 0, len(names))
	for _, name := range names {
		f := File{Path: name}
		if inBase[name] {
			data, err := g.git("-C", g.root, "show", g.baseSHA+":"+name)
			if err != nil {
				return nil, err
			}
			f.Base, f.BaseExists = data, true
		}
		data, err := os.ReadFile(filepath.Join(g.root, filepath.FromSlash(name)))
		switch {
		case err == nil:
			f.Head, f.HeadExists = data, true
		case !os.IsNotExist(err) && !isDir(filepath.Join(g.root, filepath.FromSlash(name))):
			return nil, err
		}
		if f.BaseExists && f.HeadExists && bytes.Equal(f.Base, f.Head) {
			continue
		}
		files = append(files, f)
	}
	return files, nil
}

func (g *Git) BaseTree() (string, func(), error) {
	if err := g.Resolve(); err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp("", "gotia-base-")
	if err != nil {
		return "", nil, err
	}
	dir := filepath.Join(tmp, "base")
	if _, err := g.git("-C", g.root, "worktree", "add", "--quiet", "--detach", dir, g.baseSHA); err != nil {
		os.RemoveAll(tmp)
		return "", nil, err
	}
	release := func() {
		// The worktree is clean and ours, so a plain remove suffices.
		if _, err := g.git("-C", g.root, "worktree", "remove", dir); err != nil {
			fmt.Fprintln(os.Stderr, "gotia: base worktree cleanup:", err)
		}
		os.RemoveAll(tmp)
	}
	return dir, release, nil
}

func splitZ(b []byte) []string {
	var out []string
	for s := range strings.SplitSeq(string(b), "\x00") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// Dirs compares two directory trees.
type Dirs struct {
	Base, Head string
}

func (d *Dirs) Root() string { return d.Head }

func (d *Dirs) Describe() (string, string) { return d.Base, d.Head }

func (d *Dirs) BaseTree() (string, func(), error) { return d.Base, func() {}, nil }

func (d *Dirs) Files() ([]File, error) {
	list := func(root string) (map[string]bool, error) {
		out := map[string]bool{}
		err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() {
				if e.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if !e.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = true
			return nil
		})
		return out, err
	}
	base, err := list(d.Base)
	if err != nil {
		return nil, err
	}
	head, err := list(d.Head)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(head))
	for n := range head {
		names = append(names, n)
	}
	for n := range base {
		if !head[n] {
			names = append(names, n)
		}
	}
	slices.Sort(names)

	var files []File
	for _, name := range names {
		f := File{Path: name}
		if base[name] {
			data, err := os.ReadFile(filepath.Join(d.Base, filepath.FromSlash(name)))
			if err != nil {
				return nil, err
			}
			f.Base, f.BaseExists = data, true
		}
		if head[name] {
			data, err := os.ReadFile(filepath.Join(d.Head, filepath.FromSlash(name)))
			if err != nil {
				return nil, err
			}
			f.Head, f.HeadExists = data, true
		}
		if f.BaseExists && f.HeadExists && bytes.Equal(f.Base, f.Head) {
			continue
		}
		files = append(files, f)
	}
	return files, nil
}
