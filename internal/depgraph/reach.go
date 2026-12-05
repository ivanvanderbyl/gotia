//go:build go1.27

package depgraph

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
)

type GoListModule struct {
	Path    string        `json:"Path"`
	Version string        `json:"Version,omitzero"`
	Main    bool          `json:"Main,omitzero"`
	Replace *GoListModule `json:"Replace,omitzero"`
}

type GoListPkgError struct {
	Err string `json:"Err"`
}

type GoListPkg struct {
	ImportPath   string          `json:"ImportPath"`
	Dir          string          `json:"Dir,omitzero"`
	Name         string          `json:"Name,omitzero"`
	ForTest      string          `json:"ForTest,omitzero"`
	DepOnly      bool            `json:"DepOnly,omitzero"`
	Standard     bool            `json:"Standard,omitzero"`
	Module       *GoListModule   `json:"Module,omitzero"`
	Imports      []string        `json:"Imports,omitzero"`
	TestImports  []string        `json:"TestImports,omitzero"`
	XTestImports []string        `json:"XTestImports,omitzero"`
	Deps         []string        `json:"Deps,omitzero"`
	CgoFiles     []string        `json:"CgoFiles,omitzero"`
	Incomplete   bool            `json:"Incomplete,omitzero"`
	Error        *GoListPkgError `json:"Error,omitzero"`
}

type ReachEntry struct {
	Pkg            *GoListPkg
	InternalReach  map[string]bool
	ExternalMods   map[string]string
	ProblemReasons []string
}

type ReachMap map[string]*ReachEntry

func VariantID(p *GoListPkg) string {
	if p.ForTest != "" {
		return fmt.Sprintf("%s [%s.test]", p.ImportPath, p.ForTest)
	}
	return p.ImportPath
}

// BuildReachMap streams `go list -deps -test -e -json ./...` via encoding/json/jsontext
// and computes transitive reachability with problem backpropagation (ToReachMap backprop=true).
func BuildReachMap(workDir string, buildFlags ...string) (ReachMap, error) {
	args := slices.Concat([]string{"list", "-deps", "-test", "-e", "-json"}, buildFlags, []string{"./..."})
	cmd := exec.Command("go", args...)
	cmd.Dir = workDir
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("go list failed in %s: %w", workDir, err)
	}

	raw := make(map[string]*GoListPkg)
	byImport := make(map[string][]*GoListPkg)

	dec := jsontext.NewDecoder(bytes.NewReader(out))
	for {
		var p GoListPkg
		if err := json.UnmarshalDecode(dec, &p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list json/v2 stream: %w", err)
		}
		if p.Standard {
			continue
		}
		id := VariantID(&p)
		raw[id] = &p
		byImport[p.ImportPath] = append(byImport[p.ImportPath], &p)
	}
	return computeTransitiveReach(raw, byImport), nil
}

func computeTransitiveReach(raw map[string]*GoListPkg, byImport map[string][]*GoListPkg) ReachMap {
	rm := make(ReachMap, len(raw))
	var visit func(id string, visiting map[string]bool) *ReachEntry
	visit = func(id string, visiting map[string]bool) *ReachEntry {
		if entry, ok := rm[id]; ok {
			return entry
		}
		p := raw[id]
		entry := &ReachEntry{
			Pkg:           p,
			InternalReach: make(map[string]bool),
			ExternalMods:  make(map[string]string),
		}
		if p == nil {
			entry.ProblemReasons = append(entry.ProblemReasons, "missing package metadata: "+id)
			rm[id] = entry
			return entry
		}
		if p.Error != nil {
			entry.ProblemReasons = append(entry.ProblemReasons, "go list error: "+p.Error.Err)
		}
		if p.Incomplete {
			entry.ProblemReasons = append(entry.ProblemReasons, "incomplete scan: "+id)
		}
		if len(p.CgoFiles) > 0 {
			entry.ProblemReasons = append(entry.ProblemReasons, "cgo files in "+p.ImportPath)
		}
		if p.Module != nil && !p.Module.Main {
			entry.ExternalMods[p.Module.Path] = effectiveModVersion(p.Module)
		}

		visiting[id] = true
		allImports := slices.Concat(p.Imports, p.TestImports, p.XTestImports)

		for _, imp := range allImports {
			candidates := byImport[imp]
			for _, cand := range candidates {
				if cand.ForTest != "" && cand.ForTest != p.ForTest {
					continue
				}
				cid := VariantID(cand)
				if visiting[cid] {
					continue
				}
				sub := visit(cid, visiting)
				if cand.Module != nil && cand.Module.Main {
					entry.InternalReach[cand.ImportPath] = true
				}
				for k := range sub.InternalReach {
					entry.InternalReach[k] = true
				}
				for m, v := range sub.ExternalMods {
					entry.ExternalMods[m] = v
				}
				entry.ProblemReasons = appendUnique(entry.ProblemReasons, sub.ProblemReasons...)
			}
		}
		delete(visiting, id)
		rm[id] = entry
		return entry
	}

	for id := range raw {
		visit(id, make(map[string]bool))
	}
	return rm
}

// DiffModuleUpgrades inspects BOTH base and head ReachMaps so removed, replaced,
// or newly added external module edges (including transitive external test helpers) are caught.
func DiffModuleUpgrades(baseRM, headRM ReachMap) (upgradedMods []string, affectedTestPkgs map[string]string) {
	baseMods := collectAllMods(baseRM)
	headMods := collectAllMods(headRM)
	changed := make(map[string]string)

	allModNames := make(map[string]bool)
	for m := range baseMods {
		allModNames[m] = true
	}
	for m := range headMods {
		allModNames[m] = true
	}
	for m := range allModNames {
		bv, bok := baseMods[m]
		hv, hok := headMods[m]
		if bok != hok || bv != hv {
			desc := fmt.Sprintf("%s@%s->%s", m, bv, hv)
			changed[m] = desc
			upgradedMods = append(upgradedMods, desc)
		}
	}
	slices.Sort(upgradedMods)

	affectedTestPkgs = make(map[string]string)
	for _, rm := range []ReachMap{baseRM, headRM} {
		for _, entry := range rm {
			if entry.Pkg == nil || entry.Pkg.ForTest == "" {
				continue
			}
			for m := range entry.ExternalMods {
				if desc, ok := changed[m]; ok {
					affectedTestPkgs[entry.Pkg.ForTest] = desc
				}
			}
		}
	}
	return upgradedMods, affectedTestPkgs
}

func collectAllMods(rm ReachMap) map[string]string {
	out := make(map[string]string)
	for _, e := range rm {
		for m, v := range e.ExternalMods {
			out[m] = v
		}
	}
	return out
}

func effectiveModVersion(m *GoListModule) string {
	if m.Replace != nil {
		return fmt.Sprintf("replace:%s@%s", m.Replace.Path, m.Replace.Version)
	}
	return m.Version
}

func appendUnique(dst []string, src ...string) []string {
	seen := make(map[string]bool, len(dst))
	for _, s := range dst {
		seen[s] = true
	}
	for _, s := range src {
		if !seen[s] {
			seen[s] = true
			dst = append(dst, s)
		}
	}
	return dst
}
