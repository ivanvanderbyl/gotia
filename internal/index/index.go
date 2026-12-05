//go:build go1.27

// Package index produces the facts of every workspace package, reusing
// cached facts for packages whose inputs have not changed.
//
// The facts of a package depend on its own source files and on the
// declarations, but not the function bodies, of everything it imports. The
// cache key hashes exactly that, so editing a function body invalidates one
// package and editing an exported signature invalidates the packages that
// can see it.
package index

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/ivanvanderbyl/gotia/internal/declhash"
	"github.com/ivanvanderbyl/gotia/internal/facts"
	"github.com/ivanvanderbyl/gotia/internal/load"
	"github.com/ivanvanderbyl/gotia/internal/meta"
)

// Cache stores facts between runs.
type Cache interface {
	Get(key [32]byte) ([]byte, bool)
	Put(key [32]byte, data []byte)
}

// Stats describes how much work Build did.
type Stats struct {
	Variants  int `json:"variants"`
	CacheHits int `json:"cache_hits"`
	// Inspected and DeclOnly count packages type-checked with and without
	// function bodies.
	Inspected int `json:"inspected"`
	DeclOnly  int `json:"decl_only"`
}

// Index is the facts of a workspace.
type Index struct {
	Graph *meta.Graph
	// Packages maps an import path to its facts. A package with in-package
	// tests is represented by its test variant, which is a superset.
	Packages map[string]*facts.Package
	Stats    Stats

	b *builder
}

// File returns the fingerprint of a source file of the workspace.
func (x *Index) File(path string) (*declhash.File, error) {
	fi, err := x.b.file(path)
	if err != nil {
		return nil, err
	}
	return fi.fingerprint(path)
}

// Variants returns the IDs of the package variants whose facts make up the
// index: for each workspace import path the variant compiled with its
// in-package tests if there is one, and the plain package otherwise.
func Variants(g *meta.Graph) []string {
	best := map[string]*meta.Package{}
	for _, id := range g.Order {
		p := g.Packages[id]
		if !p.Indexed() || p.IsRecompiled() {
			continue
		}
		path := p.Path()
		if cur := best[path]; cur == nil || p.IsInternalTest() {
			best[path] = p
		}
	}
	ids := make([]string, 0, len(best))
	for _, p := range best {
		ids = append(ids, p.ID)
	}
	slices.Sort(ids)
	return ids
}

type builder struct {
	g          *meta.Graph
	buildFlags []string
	cache      Cache

	mu    sync.Mutex
	files map[string]*fileInfo
	api   map[string]*apiEntry
}

type fileInfo struct {
	once sync.Once
	sum  [32]byte
	err  error

	fpOnce sync.Once
	fp     *declhash.File
	fpErr  error
}

// fingerprint parses the file. Most runs never need it for most files,
// because the hash of the package's declarations is cached.
func (fi *fileInfo) fingerprint(path string) (*declhash.File, error) {
	fi.fpOnce.Do(func() {
		src, err := os.ReadFile(path)
		if err != nil {
			fi.fpErr = err
			return
		}
		if sha256.Sum256(src) != fi.sum {
			fi.fpErr = fmt.Errorf("%s changed while it was being analysed", path)
			return
		}
		fi.fp, fi.fpErr = declhash.Parse(path, src)
	})
	return fi.fp, fi.fpErr
}

type apiEntry struct {
	once sync.Once
	sum  [32]byte
	err  error
}

func (b *builder) file(path string) (*fileInfo, error) {
	b.mu.Lock()
	fi := b.files[path]
	if fi == nil {
		fi = new(fileInfo)
		b.files[path] = fi
	}
	b.mu.Unlock()
	fi.once.Do(func() {
		src, err := os.ReadFile(path)
		if err != nil {
			fi.err = err
			return
		}
		fi.sum = sha256.Sum256(src)
	})
	return fi, fi.err
}

// readsSource reports whether a package's declarations can change without
// its module identity changing.
func readsSource(p *meta.Package) bool {
	if p.Standard || p.Module == nil {
		return false
	}
	if p.Module.Main {
		return true
	}
	return p.Module.Replace != nil && p.Module.Replace.Version == ""
}

// apiKey identifies everything an importer of id can observe at compile time.
func (b *builder) apiKey(id string) ([32]byte, error) {
	b.mu.Lock()
	e := b.api[id]
	if e == nil {
		e = new(apiEntry)
		b.api[id] = e
	}
	b.mu.Unlock()
	e.once.Do(func() {
		p := b.g.Packages[id]
		if p == nil {
			e.err = fmt.Errorf("package %q is not in the go list graph", id)
			return
		}
		h := sha256.New()
		switch {
		case p.Standard:
			fmt.Fprintf(h, "std %s %s\n", b.g.GoVersion, id)
			e.sum = [32]byte(h.Sum(nil))
			return
		case readsSource(p):
			fmt.Fprintf(h, "src %v %s\n", p.Module.Main, id)
			decls, err := b.declsKey(p)
			if err != nil {
				e.err = err
				return
			}
			h.Write(decls[:])
		default:
			fmt.Fprintf(h, "mod %s %s\n", p.Module.Identity(), id)
		}
		imports := slices.Clone(p.Imports)
		slices.Sort(imports)
		for _, imp := range imports {
			if imp == "C" {
				continue
			}
			sub, err := b.apiKey(imp)
			if err != nil {
				e.err = err
				return
			}
			fmt.Fprintf(h, "%s %x\n", imp, sub)
		}
		e.sum = [32]byte(h.Sum(nil))
	})
	return e.sum, e.err
}

// declsKey hashes the declarations of a package without its function
// bodies. The result is cached under the hash of the file contents, so an
// unchanged package is not parsed again.
func (b *builder) declsKey(p *meta.Package) ([32]byte, error) {
	names := p.SourceFiles()
	infos := make([]*fileInfo, len(names))
	src := sha256.New()
	fmt.Fprintf(src, "decls %s\n", facts.Version)
	for i, name := range names {
		fi, err := b.file(name)
		if err != nil {
			return [32]byte{}, err
		}
		infos[i] = fi
		fmt.Fprintf(src, "%s %x\n", filepath.Base(name), fi.sum)
	}
	key := [32]byte(src.Sum(nil))
	if b.cache != nil {
		if data, ok := b.cache.Get(key); ok && len(data) == sha256.Size {
			return [32]byte(data), nil
		}
	}
	h := sha256.New()
	for i, name := range names {
		fp, err := infos[i].fingerprint(name)
		if err != nil {
			return [32]byte{}, err
		}
		fmt.Fprintf(h, "%s %s %s\n", filepath.Base(name), fp.Header, fp.API)
	}
	out := [32]byte(h.Sum(nil))
	if b.cache != nil {
		b.cache.Put(key, out[:])
	}
	return out, nil
}

// factKey identifies the inputs of facts.Extract for one variant.
func (b *builder) factKey(id string) ([32]byte, error) {
	p := b.g.Packages[id]
	h := sha256.New()
	fmt.Fprintf(h, "%s %s %s %s %q %s\n", facts.Version, b.g.GoVersion, runtime.GOOS, runtime.GOARCH, b.buildFlags, id)
	for _, name := range p.SourceFiles() {
		fi, err := b.file(name)
		if err != nil {
			return [32]byte{}, err
		}
		fmt.Fprintf(h, "%s %x\n", filepath.Base(name), fi.sum)
	}
	fmt.Fprintf(h, "nongo %v\n", p.HasNonGoCode())
	imports := slices.Clone(p.Imports)
	slices.Sort(imports)
	for _, imp := range imports {
		if imp == "C" {
			continue
		}
		sub, err := b.apiKey(imp)
		if err != nil {
			return [32]byte{}, err
		}
		fmt.Fprintf(h, "%s %x\n", imp, sub)
	}
	return [32]byte(h.Sum(nil)), nil
}

// Build returns the facts of every workspace package in g.
func Build(g *meta.Graph, cache Cache, buildFlags []string) (*Index, error) {
	b := &builder{g: g, buildFlags: buildFlags, cache: cache, files: map[string]*fileInfo{}, api: map[string]*apiEntry{}}
	ids := Variants(g)
	idx := &Index{Graph: g, Packages: make(map[string]*facts.Package, len(ids)), b: b}
	idx.Stats.Variants = len(ids)

	keys := make([][32]byte, len(ids))
	errs := make([]error, len(ids))
	found := make([]*facts.Package, len(ids))
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			keys[i], errs[i] = b.factKey(id)
			if errs[i] != nil || cache == nil {
				return
			}
			if data, ok := cache.Get(keys[i]); ok {
				var p facts.Package
				if gob.NewDecoder(bytes.NewReader(data)).Decode(&p) == nil && p.ID == id {
					found[i] = &p
				}
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	indexed := map[string]bool{}
	for _, p := range g.Packages {
		if p.Indexed() {
			indexed[p.Path()] = true
		}
	}
	isIndexed := func(path string) bool { return indexed[path] }

	inspect := map[string]bool{}
	keyOf := map[string][32]byte{}
	for i, id := range ids {
		if found[i] != nil {
			idx.Packages[found[i].Path] = found[i]
			idx.Stats.CacheHits++
			continue
		}
		inspect[id] = true
		keyOf[id] = keys[i]
	}

	if len(inspect) > 0 {
		var mu sync.Mutex
		var typeErrs []string
		u := load.New(g, inspect, func(in *load.Inspected) {
			if len(in.Errors) > 0 {
				mu.Lock()
				typeErrs = append(typeErrs, fmt.Sprintf("%s: %v", in.Meta.ID, in.Errors[0]))
				mu.Unlock()
				return
			}
			p := facts.Extract(in, isIndexed)
			var buf bytes.Buffer
			if err := gob.NewEncoder(&buf).Encode(p); err == nil && cache != nil {
				cache.Put(keyOf[in.Meta.ID], buf.Bytes())
			}
			mu.Lock()
			idx.Packages[p.Path] = p
			mu.Unlock()
		})
		if err := u.Run(); err != nil {
			return nil, err
		}
		if len(typeErrs) > 0 {
			slices.Sort(typeErrs)
			return nil, fmt.Errorf("%d packages do not type-check, first: %s", len(typeErrs), typeErrs[0])
		}
		idx.Stats.Inspected, idx.Stats.DeclOnly = u.Full, u.DeclOnly
	}

	return idx, nil
}

// DiskCache keeps facts in a directory, one file per key.
type DiskCache struct{ Dir string }

func (c DiskCache) path(key [32]byte) string {
	name := fmt.Sprintf("%x", key)
	return filepath.Join(c.Dir, name[:2], name)
}

// Get returns the stored bytes. The first 32 bytes of a file are the
// checksum of the rest, so a torn write reads as a miss.
func (c DiskCache) Get(key [32]byte) ([]byte, bool) {
	data, err := os.ReadFile(c.path(key))
	if err != nil || len(data) < sha256.Size {
		return nil, false
	}
	if sum := sha256.Sum256(data[sha256.Size:]); !bytes.Equal(sum[:], data[:sha256.Size]) {
		return nil, false
	}
	return data[sha256.Size:], true
}

// Put stores data. A failed write only costs a later cache miss.
func (c DiskCache) Put(key [32]byte, data []byte) {
	path := c.path(key)
	if os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return
	}
	sum := sha256.Sum256(data)
	_, werr := tmp.Write(append(sum[:], data...))
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		os.Remove(tmp.Name())
	}
}

// DefaultCacheDir returns the gotia directory inside the Go build cache.
func DefaultCacheDir(gocache string) string {
	return filepath.Join(strings.TrimSpace(gocache), "gotia", facts.Version)
}
