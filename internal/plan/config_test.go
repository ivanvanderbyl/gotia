//go:build go1.27

package plan_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ivanvanderbyl/gotia/internal/plan"
)

func TestPatternFor(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"docs/guide", "sub"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"README.md", "sub/README.md", "sub/a[1].md"} {
		if err := os.WriteFile(filepath.Join(root, file), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sub := filepath.Join(root, "sub")

	tests := []struct {
		name, dir, arg string
		want           string
		wantErr        bool
	}{
		{name: "a name at the root is anchored there", dir: root, arg: "README.md", want: "/README.md"},
		{name: "a directory gets a trailing slash", dir: root, arg: "docs", want: "docs/"},
		{name: "a trailing slash names a directory that does not exist", dir: root, arg: "gone/", want: "gone/"},
		{name: "a path below the root", dir: root, arg: "sub/README.md", want: "sub/README.md"},
		{name: "a path is relative to the directory, not the root", dir: sub, arg: "README.md", want: "sub/README.md"},
		{name: "a path may climb to the root", dir: sub, arg: "../README.md", want: "/README.md"},
		{name: "a directory reached from another directory", dir: sub, arg: "../docs/guide", want: "docs/guide/"},
		{name: "an absolute path", dir: sub, arg: filepath.Join(root, "docs"), want: "docs/"},
		{name: "a pattern is kept as written", dir: sub, arg: "**/*.md", want: "**/*.md"},
		{name: "a path outside the repository", dir: root, arg: "../outside.md", wantErr: true},
		{name: "the root itself", dir: sub, arg: "..", wantErr: true},
		{name: "a malformed pattern", dir: root, arg: "docs/[a", wantErr: true},
		{name: "a file whose name has pattern characters", dir: sub, arg: "a[1].md", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := plan.PatternFor(root, tc.dir, tc.arg)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("PatternFor(%q) = %q, want an error", tc.arg, got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("PatternFor(%q) = %q, want %q", tc.arg, got, tc.want)
			}
		})
	}
}

func TestConfigEditsGiveAPatternOneMeaning(t *testing.T) {
	c := &plan.Config{
		Full: []string{"docs/", "/Makefile"},
		Map:  []plan.MapRule{{Paths: []string{"migrations/"}, Packages: []string{"fix/island"}}},
	}

	c.AddIgnore("docs/")
	c.AddIgnore("migrations/")
	c.AddMap("/Makefile", []string{"fix/banner"})
	c.AddMap("schema.sql", []string{"fix/banner"})
	c.Remove("schema.sql")

	// The file is read back, because a rule left without paths would make
	// every later plan fail to load it.
	file := filepath.Join(t.TempDir(), plan.ConfigName)
	if err := c.Write(file); err != nil {
		t.Fatal(err)
	}
	got, err := plan.LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Full) != 0 {
		t.Errorf("full = %q, want none: both patterns were given another meaning", got.Full)
	}
	if want := []string{"docs/", "migrations/"}; !slices.Equal(got.Ignore, want) {
		t.Errorf("ignore = %q, want %q", got.Ignore, want)
	}
	if len(got.Map) != 1 || !slices.Equal(got.Map[0].Paths, []string{"/Makefile"}) || !slices.Equal(got.Map[0].Packages, []string{"fix/banner"}) {
		t.Errorf("map = %+v, want only /Makefile for fix/banner", got.Map)
	}
}
