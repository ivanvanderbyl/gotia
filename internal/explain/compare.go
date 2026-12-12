//go:build go1.27

package explain

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Redundancy reports observations, never instructions to skip tests.
type Redundancy struct {
	Base     string       `json:"base,omitzero"`
	Head     string       `json:"head,omitzero"`
	Mutate   bool         `json:"mutate"`
	Packages []Comparison `json:"packages"`
}

// Comparison covers the cases run in one test binary.
type Comparison struct {
	Package      string          `json:"package"`
	Cases        []Case          `json:"cases"`
	Limits       []string        `json:"limits"`
	Cover        []string        `json:"suggested_cover"`
	SharedFlows  []AssertionFlow `json:"shared_flows,omitzero"`
	PartialFlows []PartialFlow   `json:"partial_flows,omitzero"`
}

// AssertionFlow records a slice once per package. Its ID covers the site,
// sources and any limits, so equal assertion hashes can have different IDs.
type AssertionFlow struct {
	ID        string   `json:"id"`
	Site      string   `json:"site"`
	Assertion string   `json:"assertion"`
	Sources   []string `json:"sources"`
	Limits    []string `json:"limits,omitzero"`
}

// PartialFlow is an assertion with unresolved dependencies.
type PartialFlow = AssertionFlow

// Case is one isolated leaf test. The evidence lists form its observed fingerprint.
type Case struct {
	Name          string        `json:"name"`
	Status        string        `json:"status"`
	Change        string        `json:"test_declaration_change,omitzero"`
	Class         string        `json:"classification"`
	CoveredBy     string        `json:"covered_by,omitzero"`
	Functions     []string      `json:"functions"`
	Outcomes      []string      `json:"outcomes"`
	Fields        []string      `json:"table_values,omitzero"`
	Rows          []string      `json:"table_rows,omitzero"`
	Repetition    *Repetition   `json:"repetition,omitzero"`
	Operations    []string      `json:"test_operations,omitzero"`
	Distinguishes []string      `json:"distinguishing_evidence,omitzero"`
	Checks        []string      `json:"assertion_sites,omitzero"`
	Flows         []string      `json:"assertion_flows,omitzero"`
	FlowIDs       []string      `json:"shared_flow_ids,omitzero"`
	PartialIDs    []string      `json:"partial_flow_ids,omitzero"`
	FlowLimits    []string      `json:"flow_limits,omitzero"`
	Assertions    []string      `json:"assertions"`
	Blocked       []string      `json:"blocked_mutants,omitzero"`
	Survived      []string      `json:"survived_mutants,omitzero"`
	Kills         []string      `json:"killed_mutants"`
	Mutations     int           `json:"mutations_run"`
	Unique        []string      `json:"unique_evidence"`
	Duration      time.Duration `json:"duration_ns,omitzero"`
}

func (c *Case) observations() []string {
	var all []string
	for i, group := range [][]string{c.Functions, c.Outcomes, c.Fields, c.Rows} {
		for _, s := range group {
			all = append(all, []string{"call ", "observe ", "field ", "row "}[i]+s)
		}
	}
	return all
}

func (c *Case) evidence() []string {
	all := c.observations()
	for _, s := range c.Assertions {
		all = append(all, "assert "+s)
	}
	for _, s := range c.Kills {
		all = append(all, "kill "+s)
	}
	return all
}

type Repetition struct {
	Site   string   `json:"site"`
	Global string   `json:"global"`
	Count  int      `json:"count"`
	Peers  []string `json:"peers,omitzero"`
}

const incompleteFlow = "incomplete data flow"
const unsupportedTable = "unsupported table value"

const blockedMutation = "blocked mutation"

func (c *Case) partial() bool {
	return c.Status == incompleteFlow || c.Status == unsupportedTable || c.Status == blockedMutation
}

// When assertion analysis is incomplete, one direction of the comparison
// is still decidable. A covering case must have every baseline observation.
// Intersect owner lists, rarest first, retaining an explicit certificate.
// Preserve that certificate for complete cases with collective overlap.
// Never infer equality or provide a reduction from this weaker evidence.
func (p *Comparison) distinguish() {
	if len(p.Limits) > 0 || len(p.Cases) < 2 {
		return
	}
	needed := false
	// A missing column on one peer must never be negative evidence
	// against it. Other peers can still be separated on that column.
	missing := map[string][]int{}
	for i, c := range p.Cases {
		if c.partial() || c.Class == "overlapping" {
			needed = true
		} else if c.Status != "pass" {
			return
		}
		if c.Status == unsupportedTable {
			found := false
			for _, field := range c.Fields {
				if name, ok := strings.CutSuffix(field, "=unknown"); ok {
					missing[name] = append(missing[name], i)
					found = true
				}
			}
			if !found {
				return
			}
		}
	}
	if !needed {
		return
	}
	p.repetitions()
	observed := make([][]string, len(p.Cases))
	owners := map[string][]int{}
	for i, c := range p.Cases {
		for _, k := range c.observations() {
			if strings.HasPrefix(k, "field ") && strings.HasSuffix(k, "=unknown") || strings.HasPrefix(k, "row ") && len(missing) > 0 {
				continue
			}
			observed[i] = append(observed[i], k)
		}
		for _, op := range c.Operations {
			observed[i] = append(observed[i], "operation "+op)
		}
		for _, k := range observed[i] {
			owners[k] = append(owners[k], i)
		}
	}
	for key, indices := range owners {
		if field, ok := strings.CutPrefix(key, "field "); ok {
			name, _, _ := strings.Cut(field, "=")
			if unknown := missing[name]; len(unknown) > 0 {
				indices = append(indices, unknown...)
				slices.Sort(indices)
				owners[key] = slices.Compact(indices)
			}
		}
	}
	for i := range p.Cases {
		c := &p.Cases[i]
		if c.Class == "stateful repetition" || (!c.partial() && c.Class != "overlapping") || len(observed[i]) == 0 || len(c.Checks) == 0 {
			continue
		}
		obs := observed[i]
		// Prefer reached operations to values such as generated IDs and
		// outcomes that can depend on map iteration order.
		rank := func(k string) int {
			if strings.HasPrefix(k, "call ") || strings.HasPrefix(k, "operation ") {
				return len(owners[k])
			}
			return len(p.Cases) + len(owners[k])
		}
		slices.SortStableFunc(obs, func(a, b string) int { return rank(a) - rank(b) })
		var proof []string
		candidates := slices.Clone(owners[obs[0]])
		for j, key := range obs {
			if len(owners[key]) == len(p.Cases) {
				continue
			}
			if j > 0 {
				prev := len(candidates)
				candidates = slices.DeleteFunc(candidates, func(other int) bool {
					_, found := slices.BinarySearch(owners[key], other)
					return !found
				})
				if len(candidates) == prev {
					continue
				}
			}
			proof = append(proof, key)
			if len(candidates) == 1 {
				if c.partial() {
					c.Class = "distinct"
				}
				if len(owners[key]) == 1 {
					proof = []string{key}
				}
				c.Distinguishes = proof
				break
			}
		}
	}
}

// compare indexes each observation by the tests that have it. The rarest
// observation bounds the search for a single test covering every item.
func (p *Comparison) compare() {
	// Prefer existing cases as witnesses for newly added duplicates.
	slices.SortFunc(p.Cases, func(a, b Case) int {
		rank := func(c Case) int {
			switch c.Change {
			case "added":
				return 2
			case "modified":
				return 1
			}
			return 0
		}
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a.Name, b.Name)
	})
	owners := map[string][]int{}
	evidence := make([][]string, len(p.Cases))
	for i := range p.Cases {
		c := &p.Cases[i]
		switch {
		case c.Status != "pass" || len(c.Functions) == 0:
			c.Class = "inconclusive"
		case len(c.Assertions) == 0 && len(c.Kills) == 0:
			c.Class = "incidental"
		default:
			evidence[i] = c.evidence()
			for _, k := range evidence[i] {
				owners[k] = append(owners[k], i)
			}
		}
	}
	for i, items := range evidence {
		if len(items) == 0 {
			continue
		}
		c := &p.Cases[i]
		candidates := owners[items[0]]
		for _, k := range items {
			if len(owners[k]) == 1 {
				c.Unique = append(c.Unique, k)
			}
			if len(owners[k]) < len(candidates) {
				candidates = owners[k]
			}
		}
		if len(c.Unique) > 0 {
			c.Class = "unique"
			continue
		}
		c.Class = "overlapping"
		// Prefer a strict superset, then the first of equal cases. This
		// makes ties stable and prevents A pointing to B pointing to A.
		best := i
		for _, j := range candidates {
			if len(evidence[j]) < len(evidence[best]) || len(evidence[j]) == len(evidence[best]) && j >= best {
				continue
			}
			if containsAll(owners, items, j) {
				best = j
			}
		}
		if best != i {
			c.CoveredBy = p.Cases[best].Name
			c.Class = "subsumed"
			if len(items) == len(evidence[best]) {
				c.Class = "duplicate"
			}
		} else if len(candidates) > 1 {
			for _, j := range candidates {
				if i != j && len(items) == len(evidence[j]) && containsAll(owners, items, j) {
					c.Class = "representative"
					break
				}
			}
		}
	}
	p.distinguish()
	// No reduction proposal for an incomplete run.
	if len(p.Limits) > 0 {
		return
	}
	for _, c := range p.Cases {
		if c.Status != "pass" {
			return
		}
	}
	p.Cover = greedy(p.Cases, evidence, owners)
}

func containsAll(owners map[string][]int, items []string, j int) bool {
	for _, k := range items {
		if _, ok := slices.BinarySearch(owners[k], j); !ok {
			return false
		}
	}
	return true
}

// Keep cases we could not analyse. Select the most new evidence per unit
// of cost, with equal weights unless the caller requested measured timings.
func greedy(cases []Case, evidence [][]string, owners map[string][]int) []string {
	gains := make([]int, len(cases))
	var keep []string
	for i, items := range evidence {
		if len(items) == 0 {
			keep = append(keep, cases[i].Name)
		}
		gains[i] = len(items)
	}
	seen := map[string]bool{}
	for len(seen) < len(owners) {
		best := -1
		var high float64
		for i, n := range gains {
			value := float64(n) / float64(max(1, cases[i].Duration))
			if value > high {
				high = value
				best = i
			}
		}
		keep = append(keep, cases[best].Name)
		for _, k := range evidence[best] {
			if seen[k] {
				continue
			}
			seen[k] = true
			for _, i := range owners[k] {
				gains[i]--
			}
		}
	}
	slices.Sort(keep)
	return keep
}

// Write renders a compact review list. JSON includes the individual observations.
func (r *Redundancy) Write(w io.Writer) {
	fmt.Fprintln(w, "Observed overlap only. Review intent and side effects before consolidating tests.")
	if !r.Mutate {
		fmt.Fprintln(w, "Mutation testing disabled. Use --mutate to compare detected regressions.")
	}
	if len(r.Packages) == 0 {
		fmt.Fprintln(w, "No matching test packages.")
	}
	for _, p := range r.Packages {
		fmt.Fprintf(w, "\n%s (%d cases)\n", p.Package, len(p.Cases))
		for _, c := range p.Cases {
			fmt.Fprintf(w, "  [%s] %s", c.Class, c.Name)
			if c.Change != "" {
				fmt.Fprintf(w, " (%s test declaration)", c.Change)
			}
			if c.CoveredBy != "" {
				fmt.Fprintf(w, " covered by %s", c.CoveredBy)
			}
			if c.Status != "pass" {
				fmt.Fprintf(w, " (%s)", c.Status)
			}
			fmt.Fprintf(w, " — functions %d, outcomes %d, assertions %d, unique observations %d", len(c.Functions), len(c.Outcomes), len(c.Assertions), len(c.Unique))
			if r.Mutate {
				fmt.Fprintf(w, ", mutants killed %d/%d", len(c.Kills), c.Mutations)
			}
			if c.Duration > 0 {
				fmt.Fprintf(w, ", %s", c.Duration)
			}
			fmt.Fprintln(w)
			for _, m := range c.Blocked {
				fmt.Fprintf(w, "    Blocked: %s\n", m)
			}
			if r := c.Repetition; r != nil && len(r.Peers) > 0 {
				fmt.Fprintf(w, "    Keep repeated setup at %s: writes %s across %d iterations\n", r.Site, r.Global, r.Count)
			}
			if len(c.Distinguishes) > 0 {
				fmt.Fprintf(w, "    No other case has all of: %s\n", strings.Join(c.Distinguishes, ", "))
			}
			for _, limit := range c.FlowLimits[:min(3, len(c.FlowLimits))] {
				fmt.Fprintf(w, "    %s\n", limit)
			}
			if len(c.FlowLimits) > 3 {
				fmt.Fprintf(w, "    %d more flow limits in JSON\n", len(c.FlowLimits)-3)
			}
		}
		for _, l := range p.Limits {
			fmt.Fprintf(w, "  incomplete: %s\n", l)
		}
		if len(p.Cover) > 0 && len(p.Cover) < len(p.Cases) {
			fmt.Fprintf(w, "  Observed cover: %d of %d cases. Review the remaining cases for distinct intent:\n", len(p.Cover), len(p.Cases))
			for _, c := range p.Cases {
				if _, kept := slices.BinarySearch(p.Cover, c.Name); !kept {
					fmt.Fprintln(w, "   ", c.Name)
				}
			}
		}
	}
}

func (p *Comparison) repetitions() {
	for i := range p.Cases {
		c := &p.Cases[i]
		r := c.Repetition
		if r == nil || c.Status != incompleteFlow || len(c.Checks) == 0 {
			continue
		}
		root, _, _ := strings.Cut(c.Name, "/")
		var peers []string
		for j, d := range p.Cases {
			if j == i || d.Repetition == nil || d.Status != incompleteFlow || !strings.HasPrefix(d.Name, root+"/") || d.Repetition.Site != r.Site || d.Repetition.Global != r.Global || d.Repetition.Count != r.Count {
				continue
			}
			if slices.Equal(c.FlowLimits, d.FlowLimits) && slices.Equal(c.Checks, d.Checks) && slices.Equal(c.Operations, d.Operations) && slices.Equal(c.evidence(), d.evidence()) {
				peers = append(peers, d.Name)
			}
		}
		if len(peers) == r.Count-1 {
			r.Peers = peers
			c.Class = "stateful repetition"
		}
	}
}
