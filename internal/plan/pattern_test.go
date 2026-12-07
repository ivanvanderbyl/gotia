//go:build go1.27

package plan

import "testing"

func TestMatchPattern(t *testing.T) {
	tests := []struct {
		pat, file string
		want      bool
	}{
		// A pattern that matches a directory covers the files under it.
		{".agents/*", ".agents/README.md", true},
		{".agents/*", ".agents/skills/review/SKILL.md", true},
		{".agents/*", "other/.agents/README.md", false},
		{".agents/*", ".agents", false},
		{"pkg/*/testdata", "pkg/fee/testdata/golden/a.json", true},
		{"pkg/*/testdata", "pkg/fee/other/a.json", false},
		{"pkg/*/testdata", "pkg/fee/rates/testdata/a.json", false},
		{"**/testdata", "pkg/fee/testdata/golden/a.json", true},
		{"docs/*.md", "docs/intro.md", true},
		{"docs/*.md", "docs/guide/intro.md", false},
		{"/README.md", "README.md", true},
		{"/README.md", "sub/README.md", false},

		// A trailing slash names a directory, and never a file.
		{"docs/", "docs/guide/intro.md", true},
		{"docs/", "src/docs/intro.md", false},
		{"pkg/*/testdata/", "pkg/fee/testdata/a.json", true},
		{"pkg/*/testdata/", "pkg/fee/testdata", false},
		{"pkg/*/testdata/", "pkg/fee/other/a.json", false},

		// A pattern without a slash is a file name, in any directory.
		{"README.md", "sub/dir/README.md", true},
		{"README.md", "README.md/notes.txt", false},
		{"*.sql", "db/migrations/001.sql", true},

		{"db/**/*.sql", "db/migrations/2026/001.sql", true},
		{"db/**/*.sql", "db/migrations/2026/README.md", false},
	}
	for _, tc := range tests {
		if got := matchPattern(tc.pat, tc.file); got != tc.want {
			t.Errorf("matchPattern(%q, %q) = %v, want %v", tc.pat, tc.file, got, tc.want)
		}
	}
}
