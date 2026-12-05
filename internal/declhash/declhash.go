//go:build go1.27

// Package declhash fingerprints the declarations of one Go source file
// without type-checking it.
//
// Fingerprints are built from the token stream, so comments, blank lines,
// indentation and trailing commas do not change them. Compiler directives are
// comments that do change behaviour, so they are hashed with the declaration
// they sit on.
package declhash

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"hash"
	"slices"
	"strconv"
	"strings"
)

const (
	// InitKey is the key shared by the init functions of a file.
	InitKey = "init"
	// BlankKey is the key shared by the blank variables of a file.
	BlankKey = "_"
)

// Import is one import spec. Name is empty for the default name, "." for a
// dot import, "_" for a blank import, or the alias.
type Import struct {
	Name string
	Path string
}

// Decl is the fingerprint of one package-level declaration.
type Decl struct {
	// Kind is 'f' for a function, 'm' for a method, 't' for a type, 'v' for
	// a variable, 'c' for a constant and 'i' for an init function.
	Kind byte
	// Hash covers the whole declaration.
	Hash string
	// Sig covers a function or method without its body.
	Sig string
	// Line and End are the first and last line of the declaration.
	Line, End int
	// Idents are the identifiers the declaration uses, sorted. A caller
	// needs them to notice that an unchanged declaration now refers to a
	// different imported package.
	Idents []string
	// Impure reports that a variable's initialiser may run code with side
	// effects when the package is initialised.
	Impure bool
	// Embed reports a //go:embed directive on a variable.
	Embed bool
}

// File is the fingerprint of one source file.
type File struct {
	Package string
	// Header covers what applies to the whole file: the package clause,
	// build constraints, file-level directives and the cgo preamble.
	Header string
	// API covers everything except function bodies. Two files with the same
	// API give importers the same type information.
	API     string
	Imports []Import
	Decls   map[string]*Decl
	// Linkname and Cgo report constructs that create calls the source does
	// not show.
	Linkname bool
	Cgo      bool
}

type span struct {
	start, end int // byte offsets, end exclusive
	keys       []string
	kind       byte
	line, last int
	h, sig     hash.Hash
	idents     map[string]bool
	impure     bool
	embed      bool
}

// Parse fingerprints src. name is used for error messages only.
func Parse(name string, src []byte) (*File, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	tf := fset.File(f.Pos())
	off := func(p token.Pos) int { return tf.Offset(p) }

	out := &File{Package: f.Name.Name, Decls: make(map[string]*Decl)}
	header := sha256.New()
	fmt.Fprintf(header, "package %s\n", f.Name.Name)
	api := sha256.New()

	for _, is := range f.Imports {
		path, err := strconv.Unquote(is.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: bad import path %s", name, is.Path.Value)
		}
		imp := Import{Path: path}
		if is.Name != nil {
			imp.Name = is.Name.Name
		}
		out.Imports = append(out.Imports, imp)
	}
	// Names under which the packages of pureCalls are imported here.
	pure := map[string]bool{}
	for _, imp := range out.Imports {
		switch imp.Path {
		case "errors", "regexp", "strings", "math", "math/big":
			if imp.Name == "" {
				pure[imp.Path[strings.LastIndexByte(imp.Path, '/')+1:]] = true
			}
		}
	}

	var spans []*span
	var bodies [][2]int
	docOwner := map[*ast.CommentGroup][]*span{}
	newSpan := func(n ast.Node, kind byte, keys ...string) *span {
		s := &span{start: off(n.Pos()), end: off(n.End()), keys: keys, kind: kind,
			line: tf.Line(n.Pos()), last: tf.Line(n.End()), h: sha256.New(), idents: map[string]bool{}}
		s.h.Write([]byte{kind, 0})
		if kind == 'f' || kind == 'm' || kind == 'i' {
			s.sig = sha256.New()
		}
		spans = append(spans, s)
		return s
	}
	own := func(s *span, groups ...*ast.CommentGroup) {
		for _, g := range groups {
			if g != nil {
				docOwner[g] = append(docOwner[g], s)
			}
		}
	}

	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.Name == "_" {
				continue // never called
			}
			key, kind := d.Name.Name, byte('f')
			if d.Recv != nil && len(d.Recv.List) == 1 {
				key, kind = ReceiverName(d.Recv.List[0].Type)+"."+d.Name.Name, 'm'
			} else if d.Name.Name == "init" {
				key, kind = InitKey, 'i'
			}
			own(newSpan(d, kind, key), d.Doc)
			if d.Body != nil {
				bodies = append(bodies, [2]int{off(d.Body.Lbrace) + 1, off(d.Body.Rbrace)})
			}
		case *ast.GenDecl:
			switch d.Tok {
			case token.IMPORT:
				for _, spec := range d.Specs {
					is := spec.(*ast.ImportSpec)
					if is.Path.Value != `"C"` {
						continue
					}
					out.Cgo = true
					for _, doc := range []*ast.CommentGroup{d.Doc, is.Doc} {
						if doc != nil {
							fmt.Fprintf(header, "cgo %s\n", doc.Text())
						}
					}
				}
			case token.CONST:
				// Constants in one group can depend on their position
				// through iota and implicit repetition, so the group
				// is one unit.
				var keys []string
				for _, spec := range d.Specs {
					for _, n := range spec.(*ast.ValueSpec).Names {
						if n.Name != "_" {
							keys = append(keys, n.Name)
						}
					}
				}
				if len(keys) > 0 {
					own(newSpan(d, 'c', keys...), d.Doc)
				}
			case token.VAR:
				for _, spec := range d.Specs {
					vs := spec.(*ast.ValueSpec)
					var keys []string
					for _, n := range vs.Names {
						keys = append(keys, n.Name)
					}
					s := newSpan(vs, 'v', keys...)
					s.impure = slices.ContainsFunc(vs.Values, func(e ast.Expr) bool { return mayHaveEffects(e, pure) })
					own(s, d.Doc, vs.Doc)
				}
			case token.TYPE:
				for _, spec := range d.Specs {
					ts := spec.(*ast.TypeSpec)
					if ts.Name.Name == "_" {
						continue
					}
					own(newSpan(ts, 't', ts.Name.Name), d.Doc, ts.Doc)
				}
			}
		}
	}
	slices.SortFunc(spans, func(a, b *span) int { return a.start - b.start })
	slices.SortFunc(bodies, func(a, b [2]int) int { return a[0] - b[0] })

	// Directives are hashed with the declaration whose doc comment or body
	// holds them, or with the file header.
	for _, g := range f.Comments {
		for _, c := range g.List {
			text, ok := directive(c.Text)
			if !ok {
				// The go command compares an example's output with
				// the comment at the end of its body.
				if s := spanAt(spans, off(c.Pos())); s != nil && s.kind == 'f' && strings.HasPrefix(s.keys[0], "Example") {
					fmt.Fprintf(s.h, "comment %s\n", c.Text)
				}
				continue
			}
			if strings.HasPrefix(text, "//go:linkname") {
				out.Linkname = true
			}
			fmt.Fprintf(api, "directive %s\n", text)
			owners := docOwner[g]
			if owners == nil {
				if s := spanAt(spans, off(c.Pos())); s != nil {
					owners = []*span{s}
				}
			}
			if owners == nil {
				fmt.Fprintf(header, "directive %s\n", text)
			}
			for _, s := range owners {
				fmt.Fprintf(s.h, "directive %s\n", text)
				if strings.HasPrefix(text, "//go:embed") {
					s.embed = true
				}
			}
		}
	}

	// One pass over the tokens feeds every declaration hash and the API hash.
	var sc scanner.Scanner
	sfile := token.NewFileSet().AddFile(name, -1, len(src))
	var scanErr error
	sc.Init(sfile, src, func(pos token.Position, msg string) {
		if scanErr == nil {
			scanErr = fmt.Errorf("%s: %s", pos, msg)
		}
	}, 0)

	type tokv struct {
		off int
		tok token.Token
		lit string
	}
	emit := func(t tokv) {
		rec := t.tok.String()
		if t.tok.IsLiteral() {
			rec += " " + t.lit
		}
		rec += "\x00"
		body := inBody(bodies, t.off)
		if !body {
			api.Write([]byte(rec))
		}
		if s := spanAt(spans, t.off); s != nil {
			s.h.Write([]byte(rec))
			if s.sig != nil && !body {
				s.sig.Write([]byte(rec))
			}
			if t.tok == token.IDENT {
				s.idents[t.lit] = true
			}
		}
	}
	var pending *tokv
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		cur := tokv{off: sfile.Offset(pos), tok: tok, lit: lit}
		if pending != nil {
			// "f(a, b,)" equals "f(a, b)" and "{ x; }" equals "{ x }".
			closer := tok == token.RPAREN || tok == token.RBRACE || (tok == token.RBRACK && pending.tok == token.COMMA)
			if !closer {
				emit(*pending)
			}
			pending = nil
		}
		if tok == token.COMMA || tok == token.SEMICOLON {
			pending = &cur
			continue
		}
		emit(cur)
	}
	if pending != nil {
		emit(*pending)
	}
	if scanErr != nil {
		return nil, scanErr
	}

	out.Header = sum(header)
	out.API = sum(api)
	for _, s := range spans {
		d := &Decl{Kind: s.kind, Hash: sum(s.h), Line: s.line, End: s.last, Impure: s.impure, Embed: s.embed}
		if s.sig != nil {
			d.Sig = sum(s.sig)
		}
		for id := range s.idents {
			d.Idents = append(d.Idents, id)
		}
		slices.Sort(d.Idents)
		for _, key := range s.keys {
			prev := out.Decls[key]
			if prev == nil {
				cp := *d
				out.Decls[key] = &cp
				continue
			}
			// Several init functions or blank variables share a key.
			prev.Hash = sumStrings(prev.Hash, d.Hash)
			prev.Sig = ""
			prev.Idents = slices.Compact(slices.Sorted(slices.Values(slices.Concat(prev.Idents, d.Idents))))
			prev.Impure = prev.Impure || d.Impure
			prev.Embed = prev.Embed || d.Embed
		}
	}
	return out, nil
}

// ReceiverName returns the name of the type a method is declared on.
func ReceiverName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return "?"
		}
	}
}

// pureCalls are the calls a syntactic check accepts as free of side effects.
var pureCalls = map[string]bool{
	"errors.New": true, "regexp.MustCompile": true, "regexp.MustCompilePOSIX": true,
	"strings.NewReplacer": true, "big.NewInt": true, "math.Inf": true, "math.NaN": true,
}

// mayHaveEffects reports whether evaluating e could do more than produce a
// value. It only sees syntax, so every call it cannot identify counts.
func mayHaveEffects(e ast.Expr, pure map[string]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.FuncLit:
			return false // not run by the initialiser
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				found = true
			}
		case *ast.CallExpr:
			switch fun := ast.Unparen(n.Fun).(type) {
			case *ast.StarExpr, *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType, *ast.StructType:
				// A conversion.
			case *ast.SelectorExpr:
				x, ok := fun.X.(*ast.Ident)
				if !ok || !pure[x.Name] || !pureCalls[x.Name+"."+fun.Sel.Name] {
					found = true
				}
			default:
				found = true
			}
		}
		return !found
	})
	return found
}

// directive reports whether a comment changes how the file is compiled.
func directive(text string) (string, bool) {
	switch {
	case strings.HasPrefix(text, "//go:generate"):
		return "", false
	case strings.HasPrefix(text, "//go:"),
		strings.HasPrefix(text, "//line "),
		strings.HasPrefix(text, "/*line "),
		strings.HasPrefix(text, "//export "),
		strings.HasPrefix(text, "//extern "),
		strings.HasPrefix(text, "// +build"),
		strings.HasPrefix(text, "//+build"):
		return strings.TrimSpace(text), true
	}
	return "", false
}

func spanAt(spans []*span, off int) *span {
	i, found := slices.BinarySearchFunc(spans, off, func(s *span, off int) int { return s.start - off })
	if found {
		return spans[i]
	}
	if i > 0 && off < spans[i-1].end {
		return spans[i-1]
	}
	return nil
}

func inBody(bodies [][2]int, off int) bool {
	i, found := slices.BinarySearchFunc(bodies, off, func(b [2]int, off int) int { return b[0] - off })
	if found {
		return true
	}
	return i > 0 && off < bodies[i-1][1]
}

func sum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)[:16]) }

func sumStrings(parts ...string) string {
	slices.Sort(parts)
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return sum(h)
}
