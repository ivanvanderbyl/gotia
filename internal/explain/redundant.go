//go:build go1.27

package explain

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ivanvanderbyl/gotia/internal/meta"
	"github.com/ivanvanderbyl/gotia/internal/plan"
)

type RedundantOptions struct {
	Dir                  string
	Patterns, BuildFlags []string
	Plan                 *plan.Plan
	Timeout              time.Duration
	MaxTests             int
	Mutate, Timings      bool
	Log                  io.Writer
}

// Redundant compares the cases of each test binary independently. When
// scoped to a change, retain all peers in affected packages for comparison.
func Redundant(opts RedundantOptions) (*Redundancy, error) {
	if opts.Timeout < 0 || opts.MaxTests < 0 {
		return nil, fmt.Errorf("negative timeout or test limit")
	}
	if opts.Timeout == 0 {
		opts.Timeout = 2 * time.Minute
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	g, err := meta.Load(meta.Options{Dir: opts.Dir, Patterns: opts.Patterns, BuildFlags: opts.BuildFlags})
	if err != nil {
		return nil, err
	}
	rep := &Redundancy{Mutate: opts.Mutate}
	if opts.Plan != nil {
		rep.Base, rep.Head = opts.Plan.Base, opts.Plan.Head
	}
	bins := g.TestBinaries()
	for _, pkg := range slices.Sorted(maps.Keys(bins)) {
		if bins[pkg].DepOnly {
			continue
		}
		if opts.Plan != nil && opts.Plan.Full == nil && !slices.ContainsFunc(opts.Plan.Packages, func(p plan.PackagePlan) bool { return p.Package == pkg }) {
			continue
		}
		p := g.Packages[pkg]
		if p == nil || !p.Indexed() {
			return nil, fmt.Errorf("cannot instrument %s outside the workspace", pkg)
		}
		fmt.Fprintf(opts.Log, "gotia redundant: %s\n", pkg)
		comp, err := comparePackage(p, opts)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pkg, err)
		}
		rep.Packages = append(rep.Packages, *comp)
	}
	return rep, nil
}

type execution struct {
	status      string
	elapsed     time.Duration
	leaves      []string
	hits        map[int]bool
	contexts    map[int][]string
	fields      []string
	rows        []string
	unsupported bool
	blocked     string
}

func pattern(name string) string {
	chunks := strings.Split(name, "/")
	for i, chunk := range chunks {
		chunks[i] = "^" + regexp.QuoteMeta(chunk) + "$"
	}
	return strings.Join(chunks, "/")
}

// A test can print without a trailing newline. Match the framing byte
// anywhere, consuming escaped markers in testing.T logs as literal text.
var progress = regexp.MustCompile(`\x1b[\x1b\x16]|\x16(?:=== (RUN|NAME) +(\S+)\r?\n|[ \t]*--- (PASS|FAIL|SKIP): (\S+) \()`)

// Only classify known runtime panics reported by the Go test runner.
// User panics, crashes and unaffiliated failures remain inconclusive.
var runtimePanic = regexp.MustCompile(`(?m)^panic: runtime error: (index out of range|slice bounds out of range|invalid memory address or nil pointer dereference).+\[recovered, repanicked\]$`)

func (tr *trace) run(name, mutant string, timeout time.Duration) (execution, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tr.exe, "-test.v=test2json", "-test.count=1", "-test.run="+pattern(name))
	cmd.Dir = tr.dir
	cmd.WaitDelay = time.Second
	file := tr.out
	if err := os.WriteFile(file, nil, 0600); err != nil {
		return execution{}, err
	}
	if mutant != "" {
		file = ""
	}
	cmd.Env = append(os.Environ(), "GOTIA_PROBE_OUT="+file, "GOTIA_MUTATION_OUT="+tr.out, "GOTIA_MUTATE="+mutant)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	r := execution{elapsed: time.Since(start), status: "no result"}
	if ctx.Err() != nil {
		r.status = "timeout"
		return r, nil
	}
	if err != nil && cmd.ProcessState == nil {
		return r, err
	}
	root, _, _ := strings.Cut(name, "/")
	started := map[string]bool{}
	names := map[string]string{}
	resumed := map[string]int{}
	prefixes := map[string]bool{}
	incomplete := false
	for _, m := range progress.FindAllSubmatch(out, -1) {
		switch string(m[1]) {
		case "RUN":
			n := string(m[2])
			if started[n] || n != root && !strings.HasPrefix(n, root+"/") {
				incomplete = true
				continue
			}
			started[n] = true
			for i, ch := range n {
				if ch == '/' {
					prefixes[n[:i]] = true
				}
			}
		case "NAME":
			resumed[string(m[2])]++
		default:
			if m[3] == nil { // escaped byte
				continue
			}
			n := string(m[4])
			if !started[n] || names[n] != "" {
				incomplete = true
			}
			names[n] = string(m[3])
			if n == name {
				r.status = strings.ToLower(names[n])
			}
		}
	}
	// Run restores the parent's NAME once per child, including when a
	// parallel child pauses. A slash in a sibling's label does not. Logs
	// can also switch NAME, so reject ambiguous parent counts.
	children := 0
	for _, n := range slices.Sorted(maps.Keys(started)) {
		if prefixes[n] && (n == root || resumed[n] > 0) {
			children += resumed[n]
		} else {
			r.leaves = append(r.leaves, n)
		}
	}
	if incomplete || len(started) != len(names) || children != len(started)-1 {
		r.status = "incomplete test output"
	}
	if mutant != "" {
		// Mutation runs record only hits on the selected condition. A
		// skipped branch cannot provide evidence of survival or a kill.
		hits, err := os.ReadFile(tr.out)
		if err != nil {
			return r, err
		}
		id, _ := strconv.Atoi(mutant[1:])
		keys := strings.Fields(string(hits))
		if !slices.Contains(keys, strconv.Itoa(id*outcomeSlots)) && !slices.Contains(keys, strconv.Itoa(id*outcomeSlots+1)) {
			r.status = "mutation not reached"
			return r, nil
		}
		if len(r.leaves) == 1 && names[r.leaves[0]] == "FAIL" {
			switch cmd.ProcessState.ExitCode() {
			case 1:
				if strings.HasPrefix(name, r.leaves[0]+"/") && !started[name] && !bytes.Contains(out, []byte("panic:")) {
					r.blocked = "parent failed before subtest"
				}
			case 2:
				if m := runtimePanic.FindSubmatch(out); r.leaves[0] == name && m != nil && bytes.Contains(out, []byte("\ntesting.tRunner.func")) {
					r.blocked = string(m[1])
				}
			}
		}
	}
	switch {
	case err != nil && (cmd.ProcessState.ExitCode() != 1 || r.status != "fail" || bytes.Contains(out, []byte("panic:"))):
		r.status = "abnormal exit"
	case err == nil && r.status == "fail":
		r.status = "inconsistent exit"
	case len(r.leaves) == 1 && r.leaves[0] != name && !strings.HasPrefix(r.leaves[0], name+"/"):
		r.status = "unexpected test"
	}
	if mutant == "" && r.status == "pass" {
		data, err := os.ReadFile(file)
		if err != nil {
			return r, err
		}
		r.hits = map[int]bool{}
		type binding struct {
			id   int
			hash string
		}
		rows := map[string][]binding{}
		selected := map[string]bool{}
		scopes := map[string]bool{}
		r.contexts = map[int][]string{}
		for _, s := range strings.Fields(string(data)) {
			if strings.HasPrefix(s, "a") {
				frames := strings.Split(s[1:], ":")
				id, err := strconv.Atoi(frames[0])
				if err != nil || id < 0 || id >= len(tr.probes) || tr.probes[id].kind != "assert" {
					return r, fmt.Errorf("invalid assertion probe %q", s)
				}
				for i := 1; i < len(frames); i++ {
					b, err := hex.DecodeString(frames[i])
					if err != nil {
						return r, err
					}
					frames[i] = string(b)
				}
				r.contexts[id] = append(r.contexts[id], strings.Join(frames[1:], "\x00"))
				continue
			}
			if row, ok := strings.CutPrefix(s, "r"); ok {
				scope, _, _ := strings.Cut(row, ".")
				selected[row], scopes[scope] = true, true
				continue
			}
			if strings.HasPrefix(s, "v") {
				probeID, hash, ok := strings.Cut(s[1:], "=")
				id, row, hasRow := strings.Cut(probeID, ":")
				k, err := strconv.Atoi(id)
				if !ok || !hasRow || err != nil || k < 0 || k >= len(tr.probes) || tr.probes[k].kind != "field" {
					return r, fmt.Errorf("invalid field probe %q", s)
				}
				rows[row] = append(rows[row], binding{k, hash})
				continue
			}
			k, err := strconv.Atoi(s)
			if err != nil || k < 0 || k >= len(tr.probes)*outcomeSlots {
				return r, fmt.Errorf("invalid probe output %q", s)
			}
			// A field counts as observed only when the selected
			// iteration emitted its actual digest.
			if tr.probes[k/outcomeSlots].kind != "field" {
				r.hits[k] = true
			} else if k%outcomeSlots == 1 {
				// The output cap only invalidates columns with dropped reads.
				r.unsupported = true
				r.fields = append(r.fields, tr.probes[k/outcomeSlots].expr+"=unknown")
			}
		}
		// Row IDs are process-local. Persist only sorted sets of bindings,
		// independent of scheduling, table order or probe numbering.
		for row, bindings := range rows {
			scope, _, _ := strings.Cut(row, ".")
			if scopes[scope] && !selected[row] {
				continue
			}
			entries := make([]string, 0, len(bindings))
			for _, b := range bindings {
				if b.hash == "unknown" {
					r.unsupported = true
				}
				r.hits[b.id*outcomeSlots] = true
				entries = append(entries, tr.probes[b.id].expr+"="+b.hash)
			}
			r.fields = append(r.fields, entries...)
			slices.Sort(entries)
			entries = slices.Compact(entries)
			if len(entries) > 1 {
				r.rows = append(r.rows, digest(entries...))
			}
		}
		slices.Sort(r.rows)
		r.rows = slices.Compact(r.rows)
	}
	return r, nil
}

func comparePackage(pkg *meta.Package, opts RedundantOptions) (*Comparison, error) {
	tmp, err := os.MkdirTemp("", "gotia-redundant-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	tr, err := buildTrace(tmp, pkg, opts.BuildFlags)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	list := exec.CommandContext(ctx, tr.exe, "-test.list=^Test")
	list.Dir = tr.dir
	list.Env = append(os.Environ(), "GOTIA_PROBE_OUT=", "GOTIA_MUTATE=")
	out, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("listing tests: %w", err)
	}
	p := &Comparison{Package: pkg.Path()}
	if pkg.HasNonGoCode() {
		p.Limits = append(p.Limits, "non-Go code is outside the probes")
	}
	var queue []string
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if token.IsIdentifier(name) && strings.HasPrefix(name, "Test") {
			queue = append(queue, name)
		}
	}
	slices.Sort(queue)
	queue = slices.Compact(queue)
	for len(queue) > 0 {
		if opts.MaxTests > 0 && len(p.Cases) >= opts.MaxTests {
			p.Limits = append(p.Limits, "test limit reached")
			break
		}
		name := queue[0]
		queue = queue[1:]
		r, err := tr.run(name, "", opts.Timeout)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(name, "/") && len(r.leaves) > 0 && !slices.Equal(r.leaves, []string{name}) {
			if r.status != "pass" {
				p.Limits = append(p.Limits, name+" discovery: "+r.status)
			}
			queue = slices.Concat(r.leaves, queue)
			continue
		}
		c := Case{Name: name, Status: r.status}
		if opts.Plan != nil {
			root, _, _ := strings.Cut(name, "/")
			for _, d := range opts.Plan.Changed {
				if d.InTest && (d.Package == p.Package || d.Package == p.Package+"_test") && d.Kind == "func" && d.Name == root && d.Change != "removed" {
					c.Change = d.Change
					break
				}
			}
		}
		if opts.Timings {
			c.Duration = r.elapsed
		}
		if r.status == "pass" && !slices.Equal(r.leaves, []string{name}) {
			c.Status = "unstable subtests"
		}
		if c.Status == "pass" {
			slices.Sort(r.fields)
			c.Fields = slices.Compact(r.fields)
			c.Rows = r.rows
			mutations := tr.decode(&c, r.hits, r.contexts)
			if r.unsupported {
				c.Status = unsupportedTable
			}
			if opts.Mutate && c.Status == "pass" {
				for _, m := range mutations {
					timeout := min(opts.Timeout, 3*r.elapsed+10*time.Second)
					result, err := tr.run(name, m.env, timeout)
					if err != nil {
						return nil, err
					}
					c.Mutations++
					if result.blocked != "" {
						// Require a second isolated reproduction. Never credit the
						// leaf with a parent failure or a runtime panic.
						again, err := tr.run(name, m.env, timeout)
						if err != nil {
							return nil, err
						}
						if again.blocked == result.blocked && slices.Equal(again.leaves, result.leaves) {
							c.Status = blockedMutation
							c.Blocked = append(c.Blocked, m.description+" ("+result.blocked+")")
							continue
						}
					}
					if !slices.Equal(result.leaves, []string{name}) || (result.status != "pass" && result.status != "fail") {
						c.Status = "inconclusive mutation"
						p.Limits = append(p.Limits, fmt.Sprintf("%s: %s (%s)", name, m.description, result.status))
						break
					}
					if result.status == "fail" {
						c.Kills = append(c.Kills, m.description)
					} else {
						c.Survived = append(c.Survived, m.description)
					}
				}
			}
		}
		p.Cases = append(p.Cases, c)
	}
	for _, id := range slices.Sorted(maps.Keys(tr.shared)) {
		p.SharedFlows = append(p.SharedFlows, tr.shared[id])
	}
	for _, id := range slices.Sorted(maps.Keys(tr.partial)) {
		p.PartialFlows = append(p.PartialFlows, tr.partial[id])
	}
	p.compare()
	return p, nil
}
