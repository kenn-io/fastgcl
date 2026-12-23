package goanalysis

import (
	"bytes"
	_ "embed"
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/objectpath"

	"github.com/golangci/golangci-lint/v2/internal/cache"
)

// A package is linted again when something it can observe changed. The key of a
// package covers the whole API of its imports, which is more than it observes:
// a new method on a widely used type changes the key of every importer.
//
// After a package is analyzed, its record therefore names the declarations of
// the main module that it can reach, with a digest of each. A later run with
// another key reuses the results if the package's own files and all these
// digests are the same.
//
// Reaching a type reaches its fields and what they consist of. Its methods are
// different, because most are irrelevant to an importer that does not name
// them. A method counts only if its name
//   - occurs as an identifier in the package,
//   - is a method name of an interface that the package can see, since it can
//     decide whether the type implements the interface, or
//   - occurs in a string literal of a linter.
//
// Some linters look further. A package counts as a whole for all importers if it
// has comments that linters read there, and for its external tests if these have
// examples, whose names refer to declarations.
//
// Linters look up declarations of well-known packages by name. Packages outside
// the main module are therefore covered as a whole, with all that they import.

// decl holds the digests of a package-level declaration.
type decl struct {
	Self    cache.Digest
	Methods map[string]cache.Digest
}

// declarations describes what importers can observe of a package.
type declarations struct {
	Decls map[string]decl
	// Package covers the package name and facts about the package.
	Package cache.Digest
}

// use is a declaration that a package reaches.
type use struct {
	Path, Name string // Name is empty for the whole package
	Digest     cache.Digest
}

// record is a cached result with what it was derived from.
type record struct {
	Outside cache.Digest // all imports, see node.outside
	Uses    []use
	Summary *summary
	Issues  []EncodingIssue
}

// maxRecords bounds the results kept for one state of a package's own files.
const maxRecords = 6

//go:embed linter_words.txt
var linterWordList string

// linterWords holds the identifiers in string literals of the linters.
var linterWords = sync.OnceValue(func() map[string]bool {
	words := map[string]bool{}
	for word := range strings.FieldsSeq(linterWordList) {
		words[word] = true
	}
	return words
})

// observesMore reports whether the results of a can depend on declarations of
// the main module that the linted package does not reach. It is true for
// analyzers that nobody has checked for this.
func observesMore(a *analysis.Analyzer) bool {
	return a.Run == nil || isUnchecked(a)
}

// interfaceCheck is an analyzer of the kit plugin. If it has facts about an
// import, it looks at all interfaces there, also those that the package does not
// reach. See summary.Contracts.
const interfaceCheck = "interfacecheck"

// sumTypes is an analyzer that has a fact about each package that declares a sum
// type. For an importer it looks up all variants of the type by name, also those
// that the importer cannot name. Such a package is therefore never represented
// by its export data, which leaves them out, and any change to it counts.
const sumTypes = "gochecksumtype"

func (n *node) declaresSumType() bool {
	for a, facts := range n.facts {
		if a.Name == sumTypes && facts != nil && !facts.empty() {
			return true
		}
	}
	return false
}

// linterDirectives are the comments that a linter reads in the source of an
// import: bodyclose at the function it calls, and exhaustruct at a type or field.
var linterDirectives = []string{"bodyclose:handled", "exhaustruct:"}

func (n *node) hasDirectives() bool {
	for _, file := range n.pkg.Syntax {
		for _, group := range file.Comments {
			for _, c := range group.List {
				if slices.ContainsFunc(linterDirectives, func(d string) bool { return strings.Contains(c.Text, d) }) {
					return true
				}
			}
		}
	}
	return false
}

var customRules atomic.Bool

// UseCustomRules says that the user has own rules for a linter. They can ask for
// anything, such as whether a type has a certain method.
func UseCustomRules() { customRules.Store(true) }

func (e *engine) canUseRecords() bool {
	if customRules.Load() {
		return false
	}
	seen := map[*analysis.Analyzer]bool{}
	var more func(a *analysis.Analyzer) bool
	more = func(a *analysis.Analyzer) bool {
		if seen[a] {
			return false
		}
		seen[a] = true
		return observesMore(a) || slices.ContainsFunc(a.Requires, more)
	}
	return e.loadMode >= LoadModeTypesInfo && !slices.ContainsFunc(e.analyzers, more)
}

func (n *node) inMainModule() bool { return n.pkg.Module != nil && n.pkg.Module.Main }

var methodPath = regexp.MustCompile(`^([^.]+)\.M(\d+)(.*)$`)

// contracts covers what [interfaceCheck] observes of a package that it has facts
// about: which types have a fact, and the methods of all exported interfaces. The
// digest is zero if there is no such fact.
//
// The analyzer asks whether types of the importer implement these interfaces. So
// this covers all methods, embedded ones included, which can come from another
// package. The types in their signatures count only by identity.
func (n *node) contracts() cache.Digest {
	marked := map[string]bool{}
	for a, facts := range n.sent {
		if a.Name == interfaceCheck {
			for _, f := range facts {
				marked[f.Path] = true
			}
		}
	}
	if len(marked) == 0 {
		return cache.Digest{}
	}

	var b bytes.Buffer
	scope := n.pkg.Types.Scope()
	for _, name := range scope.Names() {
		obj, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || !types.IsInterface(obj.Type()) || !obj.Exported() && !marked[name] {
			continue
		}
		fmt.Fprintf(&b, "interface %s marked %t alias %t ", name, marked[name], obj.IsAlias())
		if named, ok := obj.Type().(*types.Named); ok {
			fmt.Fprintf(&b, "parameters %d ", named.TypeParams().Len())
		}
		iface := obj.Type().Underlying().(*types.Interface)
		b.WriteString(typeIdentity(iface))
		if hasLocalType(iface) {
			fmt.Fprintf(&b, " local %x", n.key)
		}
		b.WriteString("\n")
		seen := map[types.Type]bool{}
		for m := range iface.Methods() {
			fmt.Fprintf(&b, "method %s %s\n", m.Id(), typeIdentity(m.Type()))
			// An alias is written by name, but it is identical to its target.
			walkTypes(m.Type(), seen, func(obj *types.TypeName) bool {
				if alias, ok := obj.Type().(*types.Alias); ok {
					fmt.Fprintf(&b, "alias %s = %s\n", typeIdentity(alias), typeIdentity(alias.Rhs()))
				}
				return false
			})
		}
	}
	return digestOf("contracts", b.Bytes())
}

// describe computes the digests of the declarations of an analyzed package.
// It leaves out facts if withFacts is false.
func (n *node) describe(enc *objectpath.Encoder, withFacts bool) (*declarations, error) {
	pkg := n.pkg.Types
	scope := pkg.Scope()

	selfs := map[string]*bytes.Buffer{}
	methods := map[string]map[string]*bytes.Buffer{}
	for _, name := range n.reachableNames() {
		obj := scope.Lookup(name)
		b := &bytes.Buffer{}
		selfs[name] = b
		fmt.Fprintf(b, "%T %t ", obj, obj.Exported())
		if hasLocalType(obj.Type()) {
			// The printed type does not identify it.
			fmt.Fprintf(b, "local %x ", n.key)
		}
		switch obj := obj.(type) {
		case *types.Const:
			fmt.Fprintf(b, "%s = %s", typeIdentity(obj.Type()), obj.Val().ExactString())
		case *types.TypeName:
			describeType(b, obj)
			named, ok := obj.Type().(*types.Named)
			if !ok || obj.IsAlias() {
				break
			}
			describeMethods(b, named)
			methods[name] = map[string]*bytes.Buffer{}
			for m := range named.Methods() {
				mb := &bytes.Buffer{}
				fmt.Fprintf(mb, "%s %s", typeIdentity(m.Signature().Recv().Type()), typeIdentity(m.Type()))
				if hasLocalType(m.Type()) {
					fmt.Fprintf(mb, " local %x", n.key)
				}
				methods[name][m.Name()] = mb
			}
		default:
			b.WriteString(typeIdentity(obj.Type()))
		}
	}
	// The constants of a type are its enumeration.
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok {
			continue
		}
		if named, ok := types.Unalias(c.Type()).(*types.Named); ok && named.Obj().Pkg() == pkg && selfs[named.Obj().Name()] != nil {
			fmt.Fprintf(selfs[named.Obj().Name()], "\nconst %s = %s", name, c.Val().ExactString())
		}
	}

	whole := &bytes.Buffer{}
	fmt.Fprintf(whole, "package %s\n", pkg.Name())
	analyzers := n.factAnalyzers()
	if !withFacts {
		analyzers = nil
	}
	for _, a := range analyzers {
		for _, f := range n.sent[a] {
			to, path := whole, f.Path
			if path != "" {
				name, _, _ := strings.Cut(path, ".")
				to = selfs[name]
				// Paths number the methods of a type. Use the name, which does
				// not change when another method is added.
				if m := methodPath.FindStringSubmatch(path); m != nil {
					obj, err := objectpath.Object(pkg, objectpath.Path(m[1]+".M"+m[2]))
					if err != nil {
						return nil, err
					}
					to, path = methods[m[1]][obj.Name()], m[3]
				}
				if to == nil {
					continue // importers cannot reach it
				}
			}
			fmt.Fprintf(to, "\nfact %s %q %T ", a.Name, path, f.Fact)
			if err := hashFact(to, f.Fact); err != nil {
				return nil, err
			}
		}
	}

	d := &declarations{Decls: make(map[string]decl, len(selfs)), Package: digestOf("package", whole.Bytes())}
	for name, b := range selfs {
		dd := decl{Self: digestOf("declaration", b.Bytes())}
		if ms := methods[name]; len(ms) > 0 {
			dd.Methods = make(map[string]cache.Digest, len(ms))
			for m, mb := range ms {
				dd.Methods[m] = digestOf("method", mb.Bytes())
			}
		}
		d.Decls[name] = dd
	}
	return d, nil
}

// reachableNames returns the package-level names that importers can reach:
// exported declarations, and unexported types that these consist of.
func (n *node) reachableNames() []string {
	pkg := n.pkg.Types
	names := map[string]bool{}
	seen := map[types.Type]bool{}
	var walk func(t types.Type)
	walk = func(t types.Type) {
		walkTypes(t, seen, func(obj *types.TypeName) bool {
			if obj.Pkg() != pkg {
				return false
			}
			if obj.Parent() == pkg.Scope() {
				names[obj.Name()] = true
			}
			if named, ok := obj.Type().(*types.Named); ok {
				for m := range named.Methods() {
					walk(m.Type())
				}
			}
			return true
		})
	}
	for _, name := range pkg.Scope().Names() {
		if obj := pkg.Scope().Lookup(name); obj.Exported() {
			names[name] = true
			walk(obj.Type())
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func describeType(b *bytes.Buffer, obj *types.TypeName) {
	params := func(list *types.TypeParamList) {
		for p := range list.TypeParams() {
			fmt.Fprintf(b, "[%s %s]", p.Obj().Name(), typeIdentity(p.Constraint()))
		}
	}
	switch t := obj.Type().(type) {
	case *types.Alias:
		params(t.TypeParams())
		fmt.Fprintf(b, "= %s", typeIdentity(t.Rhs()))
	case *types.Named:
		params(t.TypeParams())
		b.WriteString(typeIdentity(t.Underlying()))
		if hasLocalType(t.Underlying()) {
			fmt.Fprintf(b, " local")
		}
	default:
		b.WriteString(typeIdentity(t))
	}
}

// describeMethods writes what linters ask about the methods of a type without
// naming one. Both questions are from unused: whether a type has exported
// methods, and whether an empty struct has only Lock and Unlock.
func describeMethods(b *bytes.Buffer, t *types.Named) {
	exported := false
	for m := range t.Methods() {
		exported = exported || m.Exported()
	}
	fmt.Fprintf(b, " exported methods %t", exported)
	if s, ok := t.Underlying().(*types.Struct); ok && s.NumFields() == 0 {
		fmt.Fprintf(b, " methods %d", t.NumMethods())
	}
}

func digestOf(kind string, data []byte) cache.Digest {
	h, err := cache.NewDigest(kind)
	if err != nil {
		panic(err)
	}
	h.Write(data)
	return h.Sum()
}

// digest combines the declarations. If names is not nil, it leaves out others.
func (d *declarations) digest(names map[string]bool) cache.Digest {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%x\n", d.Package)
	for _, name := range slices.Sorted(maps.Keys(d.Decls)) {
		if names != nil && !names[name] {
			continue
		}
		dd := d.Decls[name]
		fmt.Fprintf(&b, "%s %x\n", name, dd.Self)
		for _, m := range slices.Sorted(maps.Keys(dd.Methods)) {
			fmt.Fprintf(&b, ".%s %x\n", m, dd.Methods[m])
		}
	}
	return digestOf("declarations", b.Bytes())
}

// hasLocalType reports whether t mentions a type declared in a function.
func hasLocalType(t types.Type) bool {
	found := false
	walkTypes(t, map[types.Type]bool{}, func(obj *types.TypeName) bool {
		if obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() {
			found = true
		}
		return false
	})
	return found
}

// walkTypes calls visit for each defined type and alias in t. It continues with
// what the type consists of if visit returns true.
func walkTypes(t types.Type, seen map[types.Type]bool, visit func(*types.TypeName) bool) {
	if t == nil || seen[t] {
		return
	}
	seen[t] = true
	walk := func(t types.Type) { walkTypes(t, seen, visit) }
	params := func(list *types.TypeParamList) {
		for p := range list.TypeParams() {
			walk(p.Constraint())
		}
	}
	switch t := t.(type) {
	case *types.Alias:
		for a := range t.TypeArgs().Types() {
			walk(a)
		}
		if visit(t.Obj()) {
			if o := t.Origin(); o != t {
				walk(o)
			} else {
				params(t.TypeParams())
				walk(t.Rhs())
			}
		}
		walk(types.Unalias(t))
	case *types.Named:
		for a := range t.TypeArgs().Types() {
			walk(a)
		}
		if visit(t.Obj()) {
			// An instance consists of its origin and the type arguments. Its
			// own fields can lead to exponentially many other instances.
			if o := t.Origin(); o != t {
				walk(o)
			} else {
				params(t.TypeParams())
				walk(t.Underlying())
			}
		}
	case *types.Pointer:
		walk(t.Elem())
	case *types.Slice:
		walk(t.Elem())
	case *types.Array:
		walk(t.Elem())
	case *types.Chan:
		walk(t.Elem())
	case *types.Map:
		walk(t.Key())
		walk(t.Elem())
	case *types.Struct:
		for f := range t.Fields() {
			walk(f.Type())
		}
	case *types.Tuple:
		for v := range t.Variables() {
			walk(v.Type())
		}
	case *types.Signature:
		params(t.TypeParams())
		walk(t.Params())
		walk(t.Results())
	case *types.Interface:
		for m := range t.ExplicitMethods() {
			walk(m.Type())
		}
		for e := range t.EmbeddedTypes() {
			walk(e)
		}
	case *types.Union:
		for term := range t.Terms() {
			walk(term.Type())
		}
	}
}

// visibleMethods decides which methods of imported types the package can
// observe.
type visibleMethods struct {
	own        map[string]bool // identifiers in the package
	interfaces []map[string]bool
}

func (v *visibleMethods) has(name string) bool {
	if v.own[name] || linterWords()[name] {
		return true
	}
	// protogetter looks for the getter of each field that the package reads.
	if field, ok := strings.CutPrefix(name, "Get"); ok && v.own[field] {
		return true
	}
	return slices.ContainsFunc(v.interfaces, func(names map[string]bool) bool { return names[name] })
}

// methodsVisible returns the filter for a package with these identifiers.
func (n *node) methodsVisible(identifiers []string) *visibleMethods {
	v := &visibleMethods{own: make(map[string]bool, len(identifiers))}
	for _, id := range identifiers {
		v.own[id] = true
	}
	n.closure.each(func(i int) {
		if names := n.e.nodes[i].interfaceMethods(); len(names) > 0 {
			v.interfaces = append(v.interfaces, names)
		}
	})
	return v
}

func (n *node) interfaceMethods() map[string]bool {
	n.interfaceOnce.Do(func() {
		n.interfaces = make(map[string]bool, len(n.summary.Interfaces))
		for _, name := range n.summary.Interfaces {
			n.interfaces[name] = true
		}
	})
	return n.interfaces
}

// scanSource returns the identifiers of the package and the method names of
// its interfaces, those in functions included.
func (n *node) scanSource() (identifiers, interfaces []string) {
	ids, methods := map[string]bool{}, map[string]bool{}
	for _, file := range n.pkg.Syntax {
		ast.Inspect(file, func(x ast.Node) bool {
			switch x := x.(type) {
			case *ast.Ident:
				ids[x.Name] = true
			case *ast.InterfaceType:
				for _, f := range x.Methods.List {
					for _, name := range f.Names {
						methods[name.Name] = true
					}
				}
			}
			return true
		})
	}
	return slices.Sorted(maps.Keys(ids)), slices.Sorted(maps.Keys(methods))
}

// findUses returns the declarations of the main module that an analyzed
// package reaches.
func (n *node) findUses(identifiers []string) []use {
	visible := n.methodsVisible(identifiers)
	reached := map[[2]string]bool{}
	whole := func(p *types.Package) { reached[[2]string{p.Path(), ""}] = true }

	seen := map[types.Type]bool{}
	var walk func(t types.Type)
	reach := func(obj types.Object) (isNew, inModule bool) {
		p := obj.Pkg()
		if p == nil {
			return false, false
		}
		d := n.e.node(p)
		if d == nil || !d.inMainModule() {
			return false, false // covered as a whole, with all that it reaches
		}
		if p == n.pkg.Types {
			return true, true
		}
		if obj.Parent() != p.Scope() {
			whole(p)
			return true, true
		}
		k := [2]string{p.Path(), obj.Name()}
		isNew = !reached[k]
		reached[k] = true
		return isNew, true
	}
	walk = func(t types.Type) {
		walkTypes(t, seen, func(obj *types.TypeName) bool {
			_, inModule := reach(obj)
			if !inModule {
				return false
			}
			if named, ok := obj.Type().(*types.Named); ok {
				for m := range named.Methods() {
					if obj.Pkg() == n.pkg.Types || visible.has(m.Name()) {
						walk(m.Type())
					}
				}
			}
			return true
		})
	}

	object := func(obj types.Object) {
		if obj == nil {
			return
		}
		if p := obj.Pkg(); p != nil && p != n.pkg.Types && obj.Parent() == p.Scope() {
			reach(obj)
		}
		walk(obj.Type())
	}
	info := n.pkg.TypesInfo
	for _, obj := range info.Uses {
		object(obj)
	}
	for _, obj := range info.Defs {
		object(obj)
	}
	for _, obj := range info.Implicits {
		object(obj)
	}
	for _, tv := range info.Types {
		walk(tv.Type)
	}
	for _, inst := range info.Instances {
		walk(inst.Type)
	}
	for _, sel := range info.Selections {
		walk(sel.Recv())
		object(sel.Obj())
	}
	for _, file := range n.pkg.Syntax {
		for _, spec := range file.Imports {
			if spec.Name != nil && spec.Name.Name == "." {
				path, _ := strconv.Unquote(spec.Path.Value)
				if imp := n.pkg.Imports[path]; imp != nil {
					reached[[2]string{imp.PkgPath, ""}] = true
				}
			}
		}
	}
	if n.hasExternalExamples() {
		for _, d := range n.direct {
			if d.inMainModule() {
				reached[[2]string{d.pkg.PkgPath, ""}] = true
			}
		}
	}

	current := n.modulePackages()
	var uses []use
	for k := range reached {
		if k[1] != "" && reached[[2]string{k[0], ""}] {
			continue
		}
		digest, ok := n.digestUse(current, k[0], k[1], visible)
		if !ok {
			return nil // a variant of the package, which records do not cover
		}
		uses = append(uses, use{k[0], k[1], digest})
	}
	slices.SortFunc(uses, func(a, b use) int {
		return strings.Compare(a.Path+" "+a.Name, b.Path+" "+b.Name)
	})
	return uses
}

// hasExternalExamples reports whether the package is an external test with
// examples. Vet looks up the declaration that the name of each one refers to.
func (n *node) hasExternalExamples() bool {
	if !strings.HasSuffix(n.pkg.Name, "_test") {
		return false
	}
	for _, file := range n.pkg.Syntax {
		for _, d := range file.Decls {
			if f, ok := d.(*ast.FuncDecl); ok && f.Recv == nil && strings.HasPrefix(f.Name.Name, "Example") {
				return true
			}
		}
	}
	return false
}

// modulePackages returns the transitive imports in the main module by path.
func (n *node) modulePackages() map[string]*node {
	byPath := map[string]*node{}
	n.closure.each(func(i int) {
		if d := n.e.nodes[i]; d.inMainModule() {
			byPath[d.pkg.PkgPath] = d
		}
	})
	return byPath
}

func (n *node) digestUse(current map[string]*node, path, name string, visible *visibleMethods) (cache.Digest, bool) {
	d := current[path]
	if d == nil || d.err != nil {
		return cache.Digest{}, false
	}
	if name == "" {
		return d.output, true
	}
	decls := d.summary.Decls
	if decls == nil {
		return cache.Digest{}, false
	}
	dd, ok := decls.Decls[name]
	if !ok {
		return cache.Digest{}, false
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "%x\n", dd.Self)
	for _, m := range slices.Sorted(maps.Keys(dd.Methods)) {
		if visible.has(m) {
			fmt.Fprintf(&b, "%s %x\n", m, dd.Methods[m])
		}
	}
	return digestOf("use", b.Bytes()), true
}

// recordsUsable reports whether records describe everything that the package
// observes. They do not if a summary below it is incomplete.
func (n *node) recordsUsable() bool {
	if !n.e.records || !n.inMainModule() {
		return false
	}
	usable := true
	n.closure.each(func(i int) { usable = usable && !n.e.nodes[i].incomplete })
	return usable
}

// outside covers what a package observes of its imports apart from single
// declarations of the main module.
func (n *node) outside() cache.Digest {
	// Another module can import the main module. findUses does not look into
	// its types, so what they consist of counts as a whole too.
	behind := make(bitset, len(n.closure))
	n.closure.each(func(i int) {
		if d := n.e.nodes[i]; !d.inMainModule() {
			behind.union(d.closure)
		}
	})

	var b bytes.Buffer
	n.closure.each(func(i int) {
		d := n.e.nodes[i]
		if !d.inMainModule() {
			fmt.Fprintf(&b, "%s %x\n", d.pkg.ID, d.output)
			return
		}
		fmt.Fprintf(&b, "%s %x\n", d.pkg.PkgPath, d.summary.Package)
		if behind.has(i) || d.summary.Directives {
			fmt.Fprintf(&b, "whole %x\n", d.output)
		}
		if d.summary.Facts[sumTypes] != nil {
			fmt.Fprintf(&b, "%s %x\n", sumTypes, d.output)
		}
		if d.summary.Facts[interfaceCheck] != nil {
			fmt.Fprintf(&b, "%s %x\n", interfaceCheck, d.summary.Contracts)
		}
	})
	return digestOf("outside", b.Bytes())
}

// recordKey identifies the package's own files and settings.
func (n *node) recordKey(kind string) cache.Digest {
	return n.subkeyOf(n.own, "records "+kind)
}

type records struct {
	Identifiers []string
	List        []record // newest first
}

// findRecord returns an earlier result that is still valid.
func (n *node) findRecord(kind string) *record {
	if !n.recordsUsable() {
		return nil
	}
	var rs records
	if ok, err := n.e.cache.GetGob(n.recordKey(kind), &rs); !ok || err != nil {
		return nil
	}
	outside := n.outside()
	current := n.modulePackages()
	var visible *visibleMethods
	for i := range rs.List {
		r := &rs.List[i]
		if r.Outside != outside {
			continue
		}
		if visible == nil {
			visible = n.methodsVisible(rs.Identifiers)
		}
		same := !slices.ContainsFunc(r.Uses, func(u use) bool {
			digest, ok := n.digestUse(current, u.Path, u.Name, visible)
			return !ok || digest != u.Digest
		})
		if same {
			return r
		}
	}
	return nil
}

func (n *node) saveRecord(kind string, r record) {
	if !n.usesKnown {
		return
	}
	r.Outside, r.Uses = n.usesOutside, n.uses
	key := n.recordKey(kind)
	var rs records
	if ok, err := n.e.cache.GetGob(key, &rs); !ok || err != nil {
		rs = records{}
	}
	rs.Identifiers = n.identifiers
	rs.List = slices.Insert(rs.List, 0, r)
	if len(rs.List) > maxRecords {
		rs.List = rs.List[:maxRecords]
	}
	if err := n.e.cache.PutGob(key, rs); err != nil {
		n.e.log.Warnf("Failed to save records of %s: %s", n.pkg.PkgPath, err)
	}
}

// rememberUses computes what the results of an analyzed package depend on.
// It needs the syntax and types of the package.
func (n *node) rememberUses() {
	if !n.recordsUsable() {
		return
	}
	uses := n.findUses(n.identifiers)
	if uses == nil && len(n.modulePackages()) > 0 && n.reachesModule() {
		return
	}
	n.uses, n.usesOutside, n.usesKnown = uses, n.outside(), true
}

// reachesModule reports whether a direct import is in the main module, so that
// having no uses means that they could not be determined.
func (n *node) reachesModule() bool {
	return slices.ContainsFunc(n.direct, (*node).inMainModule)
}
