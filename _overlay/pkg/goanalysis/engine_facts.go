package goanalysis

import (
	"bytes"
	"cmp"
	"encoding/gob"
	"fmt"
	"go/token"
	"go/types"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/types/objectpath"

	"github.com/golangci/golangci-lint/v2/internal/cache"
)

type factKey struct {
	obj types.Object // nil for a package fact
	typ reflect.Type
}

// factSet holds the facts one analyzer exported for one package.
// Facts stay with the package that owns them. Importers look them up there,
// instead of each importer copying the facts of all its dependencies.
type factSet struct {
	decode sync.Once
	raw    []byte // cached encoding, decoded on first use
	n      *node

	m map[factKey]analysis.Fact
}

// encodedFact is the cached form of a fact.
type encodedFact struct {
	Path string // empty for a package fact
	Fact analysis.Fact
}

func (s *factSet) facts() map[factKey]analysis.Fact {
	s.decode.Do(func() {
		if s.raw == nil {
			return
		}
		s.m = map[factKey]analysis.Fact{}
		var encoded []encodedFact
		if err := gob.NewDecoder(bytes.NewReader(s.raw)).Decode(&encoded); err != nil {
			panic(fmt.Sprintf("decode facts of %s: %v", s.n.pkg.PkgPath, err))
		}
		for _, f := range encoded {
			key := factKey{typ: factType(f.Fact)}
			if f.Path != "" {
				obj, err := objectpath.Object(s.n.exported, objectpath.Path(f.Path))
				if err != nil {
					// The object does not appear in the package's API.
					continue
				}
				key.obj = obj
			}
			s.m[key] = f.Fact
		}
		s.raw = nil
	})
	return s.m
}

func (n *node) setCachedFacts(facts map[string][]byte) {
	n.facts = make(map[*analysis.Analyzer]*factSet, len(facts))
	for _, a := range n.factAnalyzers() {
		if raw := facts[a.Name]; raw != nil {
			n.facts[a] = &factSet{raw: raw, n: n}
		}
	}
}

// visibleFacts returns the facts that importers can see, in a stable order.
// If names is not nil, it keeps only facts about these package-level names and
// what they contain, and facts about the package.
func visibleFacts(pkg *types.Package, facts map[factKey]analysis.Fact, enc *objectpath.Encoder, names map[string]bool) []encodedFact {
	var visible []encodedFact
	for k, f := range facts {
		if k.obj == nil {
			visible = append(visible, encodedFact{Fact: f})
			continue
		}
		if !exportedFrom(k.obj, pkg) {
			continue
		}
		path, err := enc.For(k.obj)
		if err != nil {
			continue // not addressable from another package
		}
		if name, _, _ := strings.Cut(string(path), "."); names != nil && !names[name] {
			continue
		}
		visible = append(visible, encodedFact{Path: string(path), Fact: f})
	}
	slices.SortFunc(visible, func(a, b encodedFact) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path),
			cmp.Compare(reflect.TypeOf(a.Fact).String(), reflect.TypeOf(b.Fact).String()))
	})
	return visible
}

// saveSummary computes the output of an analyzed package and caches it.
func (n *node) saveSummary() {
	sum := summary{Facts: map[string][]byte{}}
	if n.imported {
		var err error
		n.track("summarize", func() { err = n.summarize(&sum) })
		if err != nil {
			// Importers may see any change of the package. Leave the summary
			// out of the cache, which needs all facts. This run has them.
			n.incomplete = true
			n.e.log.Warnf("Failed to summarize %s: %s", n.pkg.PkgPath, err)
			n.output = n.key
			n.summary.Parts = map[string]cache.Digest{"unknown": n.key}
			return
		}
		n.saveTypes()
	}
	n.summary, n.output = sum, sum.Output

	n.track("write cache", func() {
		if err := n.e.cache.PutGob(n.subkey(n.summaryKind()), sum); err != nil {
			n.e.log.Warnf("Failed to save summary of %s: %s", n.pkg.PkgPath, err)
		}
	})
}

func (n *node) summarize(sum *summary) error {
	pkg := n.pkg.Types
	sum.Names = pkg.Scope().Names()

	enc := new(objectpath.Encoder)
	for _, a := range n.factAnalyzers() {
		facts := visibleFacts(pkg, n.facts[a].facts(), enc, nil)
		if len(facts) == 0 {
			continue
		}
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(facts); err != nil {
			return fmt.Errorf("encode %s facts: %w", a.Name, err)
		}
		sum.Facts[a.Name] = buf.Bytes()
	}
	sum.Interfaces = n.interfaceNames
	var err error
	if n.e.records && n.inMainModule() {
		if sum.Decls, err = n.describe(enc, true); err != nil {
			return err
		}
		sum.Package = sum.Decls.Package
	}
	if sum.Parts, err = n.digest(enc, nil); err != nil {
		return err
	}
	if sum.Output, err = joinParts(sum.Parts); err != nil {
		return err
	}
	sum.Base = sum.Output

	if n.plain == nil || n.sameSrc {
		return nil
	}
	// Both are analyzed at the same time, so the plain package may not be done.
	// It needs a slot to finish. Give this one back meanwhile.
	<-n.e.pkgSlot
	<-n.plain.digested
	n.e.pkgSlot <- struct{}{}
	if n.plain.err != nil || n.plain.incomplete {
		return nil
	}
	keep := make(map[string]bool, len(n.plain.summary.Names))
	for _, name := range n.plain.summary.Names {
		keep[name] = true
	}
	base, err := n.digest(enc, keep)
	if err != nil {
		return err
	}
	sum.Base, err = joinParts(base)
	return err
}

func joinParts(parts map[string]cache.Digest) (cache.Digest, error) {
	h, err := cache.NewDigest("output")
	if err != nil {
		return cache.Digest{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		fmt.Fprintf(h, "%s %x\n", name, parts[name])
	}
	return h.Sum(), nil
}

// digest hashes what importers can observe of the package-level names, or of
// all names if names is nil. The API and the facts of each analyzer are apart,
// so statistics can tell which one changed.
func (n *node) digest(enc *objectpath.Encoder, names map[string]bool) (map[string]cache.Digest, error) {
	parts := map[string]cache.Digest{}
	api, err := n.describe(enc, false)
	if err != nil {
		return nil, err
	}
	parts["api"] = api.digest(names)
	for _, a := range n.factAnalyzers() {
		h, err := cache.NewDigest("facts")
		if err != nil {
			return nil, err
		}
		for _, f := range visibleFacts(n.pkg.Types, n.facts[a].facts(), enc, names) {
			fmt.Fprintf(h, "fact %q %T ", f.Path, f.Fact)
			if err := hashFact(h, f.Fact); err != nil {
				return nil, err
			}
		}
		parts["facts "+a.Name] = h.Sum()
	}
	return parts, nil
}

func (n *node) saveTypes() { n.track("write types", n.writeTypes) }

func (n *node) writeTypes() {
	var buf bytes.Buffer
	if err := writeExport(&buf, n.pkg.Fset, n.pkg.Types); err != nil {
		return // importers load the declarations
	}
	n.typesBlob = buf.Bytes()
	if err := n.e.cache.PutBlob(n.subkey("types"), buf.Bytes()); err != nil {
		n.e.log.Warnf("Failed to save types of %s: %s", n.pkg.PkgPath, err)
	}
}

func writeExport(w io.Writer, fset *token.FileSet, pkg *types.Package) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("export: %v", p)
		}
	}()
	return gcexportdata.Write(w, fset, pkg)
}

// exportedFrom reports whether obj may be visible to a package that imports pkg.
// This includes not just the exported members of pkg, but also unexported
// constants, types, fields, and methods, perhaps belonging to other packages,
// that find their way into the API.
// It is an overapproximation, copied from golang.org/x/tools/go/analysis/checker.
func exportedFrom(obj types.Object, pkg *types.Package) bool {
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Exported() && obj.Pkg() == pkg ||
			obj.Signature().Recv() != nil
	case *types.Var:
		if obj.IsField() {
			return true
		}
		return obj.Pkg() == pkg
	case *types.TypeName, *types.Const:
		return true
	}
	return false // Nil, Builtin, Label, or PkgName
}

// visible reports whether a fact about obj, owned by node d, reaches node n.
// Facts travel one import at a time and each step applies exportedFrom, so an
// indirect importer sees no facts about functions and variables.
func (n *node) visible(obj types.Object, d *node) bool {
	if slices.Contains(n.direct, d) {
		return exportedFrom(obj, d.exported)
	}
	return n.closure.has(d.index) && exportedFrom(obj, nil)
}

func (act *action) importObjectFact(obj types.Object, ptr analysis.Fact) bool {
	if obj == nil {
		panic("nil object")
	}
	if obj.Pkg() == nil {
		return false
	}
	key := factKey{obj, factType(ptr)}
	facts := act.facts
	if d := act.n.e.node(obj.Pkg()); d != act.n {
		if d == nil || d.facts[act.a] == nil || !act.n.visible(obj, d) {
			return false
		}
		facts = d.facts[act.a].facts()
	}
	return copyFact(facts[key], ptr)
}

func (act *action) importPackageFact(pkg *types.Package, ptr analysis.Fact) bool {
	if pkg == nil {
		panic("nil package")
	}
	key := factKey{typ: factType(ptr)}
	facts := act.facts
	if d := act.n.e.node(pkg); d != act.n {
		if d == nil || d.facts[act.a] == nil || !act.n.closure.has(d.index) {
			return false
		}
		facts = d.facts[act.a].facts()
	}
	return copyFact(facts[key], ptr)
}

func copyFact(fact, ptr analysis.Fact) bool {
	if fact == nil {
		return false
	}
	reflect.ValueOf(ptr).Elem().Set(reflect.ValueOf(fact).Elem())
	return true
}

func (act *action) exportObjectFact(obj types.Object, fact analysis.Fact) {
	if obj.Pkg() != act.n.pkg.Types {
		panic(fmt.Sprintf("internal error: in analysis %s of package %s: Fact.Set(%s, %T): can't set facts on objects belonging another package",
			act.a, act.n.pkg, obj, fact))
	}
	act.facts[factKey{obj, factType(fact)}] = fact
}

func (act *action) exportPackageFact(fact analysis.Fact) {
	act.facts[factKey{typ: factType(fact)}] = fact
}

// eachFact calls f with every fact of the package and of its dependencies.
func (act *action) eachFact(f func(d *node, k factKey, fact analysis.Fact)) {
	for k, fact := range act.facts {
		f(act.n, k, fact)
	}
	act.n.closure.each(func(i int) {
		d := act.n.e.nodes[i]
		s := d.facts[act.a]
		if s == nil {
			return
		}
		if err := d.ensureTypes(); err != nil {
			panic(err)
		}
		for k, fact := range s.facts() {
			f(d, k, fact)
		}
	})
}

func (act *action) allObjectFacts() []analysis.ObjectFact {
	var facts []analysis.ObjectFact
	act.eachFact(func(d *node, k factKey, fact analysis.Fact) {
		if k.obj != nil && (d == act.n || act.n.visible(k.obj, d)) {
			facts = append(facts, analysis.ObjectFact{Object: k.obj, Fact: fact})
		}
	})
	return facts
}

func (act *action) allPackageFacts() []analysis.PackageFact {
	var facts []analysis.PackageFact
	act.eachFact(func(d *node, k factKey, fact analysis.Fact) {
		if k.obj == nil {
			pkg := d.exported
			if d == act.n {
				pkg = d.pkg.Types
			}
			facts = append(facts, analysis.PackageFact{Package: pkg, Fact: fact})
		}
	})
	return facts
}
