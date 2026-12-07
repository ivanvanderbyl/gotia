//go:build go1.27

package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ivanvanderbyl/gotia"
)

func TestStepOutputs(t *testing.T) {
	// A plan with n packages: the first runs in full and each of the rest
	// runs one test.
	planOf := func(n int) (*gotia.Plan, []string) {
		p := &gotia.Plan{Patterns: []string{"./..."}}
		var candidates []string
		for i := range n {
			pkg := fmt.Sprintf("example.com/shop/p%d", i)
			candidates = append(candidates, pkg)
			if i == 0 {
				p.Packages = append(p.Packages, gotia.PackagePlan{Package: pkg, Whole: true})
				continue
			}
			p.Packages = append(p.Packages, gotia.PackagePlan{Package: pkg, Tests: []gotia.TestSelection{{Name: fmt.Sprintf("Test%d", i)}}})
		}
		return p, candidates
	}
	full := &gotia.Plan{Patterns: []string{"./..."}, Full: &gotia.FullSuite{Reason: "go.work changed"}}

	cases := []struct {
		name       string
		plan       *gotia.Plan
		candidates []string
		sharding   sharding
		want       []string
	}{
		{
			name: "without shards, only whether anything runs",
			plan: func() *gotia.Plan { p, _ := planOf(3); return p }(),
			want: []string{"run=true", "full-suite=false"},
		},
		{
			name:     "no test to run starts no shard",
			plan:     &gotia.Plan{Patterns: []string{"./..."}},
			sharding: sharding{limit: 4, size: 1},
			want:     []string{"run=false", "full-suite=false", "shard-count=0", "shard-matrix=[]", `matrix={"include":[]}`},
		},
		{
			name:       "as many packages as one shard holds stay in one shard",
			plan:       func() *gotia.Plan { p, _ := planOf(3); return p }(),
			candidates: func() []string { _, c := planOf(3); return c }(),
			sharding:   sharding{limit: 2, size: 3},
			want: []string{"run=true", "full-suite=false", "shard-count=1", "shard-matrix=[0]",
				`matrix={"include":[{"shard":0,"args":"example.com/shop/p0\n-run=^(Test1)$|^(Test2)$ example.com/shop/p1 example.com/shop/p2"}]}`},
		},
		{
			name:       "one package more starts a second shard, and the packages are dealt in turn",
			plan:       func() *gotia.Plan { p, _ := planOf(4); return p }(),
			candidates: func() []string { _, c := planOf(4); return c }(),
			sharding:   sharding{limit: 2, size: 3},
			want: []string{"run=true", "full-suite=false", "shard-count=2", "shard-matrix=[0,1]",
				`matrix={"include":[{"shard":0,"args":"example.com/shop/p0\n-run=^(Test2)$ example.com/shop/p2"},{"shard":1,"args":"-run=^(Test1)$|^(Test3)$ example.com/shop/p1 example.com/shop/p3"}]}`},
		},
		{
			name:       "the shard limit holds however many packages there are",
			plan:       full,
			candidates: []string{"example.com/shop/a", "example.com/shop/b", "example.com/shop/c"},
			sharding:   sharding{limit: 2, size: 1},
			want: []string{"run=true", "full-suite=true", "shard-count=2", "shard-matrix=[0,1]",
				`matrix={"include":[{"shard":0,"args":"example.com/shop/a example.com/shop/c"},{"shard":1,"args":"example.com/shop/b"}]}`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, notes, err := stepOutputs(tc.plan, tc.candidates, tc.sharding)
			if err != nil {
				t.Fatal(err)
			}
			if len(notes) > 0 {
				t.Errorf("notes: %q", notes)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("outputs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// A job receives its matrix entry in an environment variable of limited
// size, so a shard whose -run filters do not fit runs its packages in full.
func TestStepOutputsDropsFiltersThatDoNotFit(t *testing.T) {
	long := strings.Repeat("x", matrixEntryLimit)
	p := &gotia.Plan{Patterns: []string{"./..."}, Packages: []gotia.PackagePlan{
		{Package: "example.com/shop/a", Tests: []gotia.TestSelection{{Name: "Test" + long}}},
		{Package: "example.com/shop/b", Tests: []gotia.TestSelection{{Name: "TestB"}}},
	}}

	got, notes, err := stepOutputs(p, []string{"example.com/shop/a", "example.com/shop/b"}, sharding{limit: 2, size: 1})
	if err != nil {
		t.Fatal(err)
	}

	want := `matrix={"include":[{"shard":0,"args":"example.com/shop/a"},{"shard":1,"args":"-run=^(TestB)$ example.com/shop/b"}]}`
	if got[len(got)-1] != want {
		t.Errorf("matrix output:\n%.300s\nwant:\n%s", got[len(got)-1], want)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "shard 0") {
		t.Errorf("notes = %q, want one that names shard 0", notes)
	}
}
