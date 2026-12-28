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
// Private fields of a struct count unless the package reaches it only behind a
// pointer, see engine_reach.go.
//
// This holds for packages of all modules. Linters also look up declarations of
// well-known packages by name, so there are two exceptions outside the main
// module, see tracked and lookups. The standard library counts as a whole.

// decl holds the digests of a package-level declaration.
type decl struct {
	Self    cache.Digest // without the private fields of a struct
	Fields  cache.Digest // all fields of a struct with private ones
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
	Private    bool   // whether private fields count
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

// The builder collects these from the source of the linters.
var (
	//go:embed linter_words.txt
	linterWordList string // identifiers in string literals
	//go:embed linter_names.txt
	linterNameList string // names that a string literal can be meant to look up
	//go:embed linter_paths.txt
	linterPathList string // import paths in string literals
)

var (
	linterWords = sync.OnceValue(func() map[string]bool { return setOf(linterWordList) })
	linterNames = sync.OnceValue(func() map[string]bool { return setOf(linterNameList) })
	linterPaths = sync.OnceValue(func() []string { return strings.Fields(linterPathList) })
)

func setOf(list string) map[string]bool {
	set := map[string]bool{}
	for word := range strings.FieldsSeq(list) {
		set[word] = true
	}
	return set
}

// namedByLinter reports whether a linter mentions the package. It can then look
// up any declaration there, also one with a name that it puts together. A linter
// can mean all packages below a path, or a vendored copy.
func namedByLinter(pkgPath string) bool {
	return slices.ContainsFunc(linterPaths(), func(p string) bool {
		return pkgPath == p || strings.HasPrefix(pkgPath, p+"/") || strings.HasSuffix(pkgPath, "/"+p)
	})
}

// observesMore reports whether the results of a can depend on declarations of
// the main module that the linted package does not reach. It is true for
// analyzers that nobody has checked for this.
func observesMore(a *analysis.Analyzer) bool {
	return a.Run == nil || isUnchecked(a) || checksTypeSwitches(a)
}

// checksTypeSwitches reports whether a is exhaustive with the option to check type
// switches. It then looks for all types of all imports that implement an interface.
func checksTypeSwitches(a *analysis.Analyzer) bool {
	check := a.Flags.Lookup("check")
	return a.Name == "exhaustive" && (check == nil || strings.Contains(check.Value.String(), "typeswitch"))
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

// isTracked reports whether records list the single declarations that they use of
// the package. Otherwise any change to its output counts.
func (n *node) isTracked() bool {
	return n.inMainModule() || n.pkg.Module != nil && !namedByLinter(n.pkg.PkgPath)
}

// lookups covers the declarations with a name that a linter mentions. The linter
// can look for them in any import, and it may recognize the package by something
// else than its path.
func (d *declarations) lookups() cache.Digest {
	names := map[string]bool{}
	for name := range d.Decls {
		if linterNames()[name] {
			names[name] = true
		}
	}
	return d.digest(names)
}

// hasPackageFacts reports whether an analyzer has facts about the package itself.
func (n *node) hasPackageFacts() bool {
	for _, facts := range n.sent {
		if slices.ContainsFunc(facts, func(f encodedFact) bool { return f.Path == "" }) {
			return true
		}
	}
	return false
}

var methodPath = regexp.MustCompile(`^([^.]+)\.M(\d+)(.*)$`)

// contracts covers what [interfaceCheck] observes of a package that it has facts
// about: which types have a fact, and the methods of all exported interfaces. The
// digest is zero if there is no such fact.
//
// The analyzer asks whether types of the importer implement these interfaces. So
// this covers all methods, embedded ones included, which can come from another
// package. The types in their signatures count only by identity, but that too can
// change with another package, see exactIdentity.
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
		iface := obj.Type().Underlying()
		// The analyzer tells embedded methods from others. Only the first
		// description does.
		b.WriteString(typeIdentity(iface) + " " + exactIdentity(iface))
		if hasLocalType(iface) {
			fmt.Fprintf(&b, " local %x", n.key)
		}
		b.WriteString("\n")
	}
	return digestOf("contracts", b.Bytes())
}

// describe computes the digests of the declarations of an analyzed package.
// It leaves out facts if withFacts is false.
func (n *node) describe(enc *objectpath.Encoder, withFacts bool) (*declarations, error) {
	pkg := n.pkg.Types
	scope := pkg.Scope()

	selfs := map[string]*bytes.Buffer{}
	fields := map[string]cache.Digest{}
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
			named, ok := obj.Type().(*types.Named)
			if !ok || obj.IsAlias() {
				describeType(b, obj, nil)
				break
			}
			underlying := named.Underlying()
			if s, ok := underlying.(*types.Struct); ok {
				n.describePromoted(b, named, s)
				if visible, private := withoutPrivate(s, pkg); private {
					all := typeIdentity(s)
					if hasLocalType(s) {
						all += fmt.Sprintf(" local %x", n.key)
					}
					fields[name] = digestOf("fields", []byte(all))
					underlying = visible
				}
			}
			describeType(b, obj, underlying)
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
	enums := map[string]*bytes.Buffer{} // by constant
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok {
			continue
		}
		if named, ok := types.Unalias(c.Type()).(*types.Named); ok && named.Obj().Pkg() == pkg && selfs[named.Obj().Name()] != nil {
			enums[name] = selfs[named.Obj().Name()]
			fmt.Fprintf(enums[name], "\nconst %s = %s", name, c.Val().ExactString())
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
			// exhaustive has facts about constants that decide whether they belong
			// to the enumeration.
			if enum := enums[path]; enum != nil {
				fmt.Fprintf(enum, "\nfact %s %q %T ", a.Name, path, f.Fact)
				if err := hashFact(enum, f.Fact); err != nil {
					return nil, err
				}
			}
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
		dd := decl{Self: digestOf("declaration", b.Bytes()), Fields: fields[name]}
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

// describeType writes the declaration of a type. A defined type consists of
// underlying.
func describeType(b *bytes.Buffer, obj *types.TypeName, underlying types.Type) {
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
		b.WriteString(typeIdentity(underlying))
		if hasLocalType(underlying) {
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

// describePromoted writes the private methods that a struct gets from embedded
// fields. A private field with the same name hides such a method, and then the
// type no longer implements an interface that has it.
//
// It leaves out methods from packages that count as a whole. The private methods of
// os.File, for example, differ by system, and platforms does not compare them.
func (n *node) describePromoted(b *bytes.Buffer, t *types.Named, s *types.Struct) {
	embeds := false
	for f := range s.Fields() {
		embeds = embeds || f.Embedded()
	}
	if !embeds {
		return
	}
	for m := range types.NewMethodSet(types.NewPointer(t)).Methods() {
		if len(m.Index()) == 1 || m.Obj().Exported() {
			continue
		}
		if d := n.e.node(m.Obj().Pkg()); d != nil && d.tracked {
			fmt.Fprintf(b, " promotes %s", m.Obj().Id())
		}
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
		fmt.Fprintf(&b, "%s %x %x\n", name, dd.Self, dd.Fields)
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

// findUses returns the declarations of tracked packages that an analyzed package
// reaches. It is not ok if records cannot describe them.
func (n *node) findUses(identifiers []string) (uses []use, ok bool) {
	visible := n.methodsVisible(identifiers)
	reached := map[[2]string]reach{}
	// visit records a declaration and reports whether its package is tracked.
	visit := func(obj types.Object, how reach) bool {
		p := obj.Pkg()
		if p == nil {
			return false
		}
		d := n.e.node(p)
		if d == nil || !d.tracked {
			return false // covered as a whole, with all that it reaches
		}
		if p == n.pkg.Types {
			return true
		}
		k := [2]string{p.Path(), obj.Name()}
		if obj.Parent() != p.Scope() {
			k[1] = "" // the whole package
		}
		reached[k] = max(reached[k], how)
		return true
	}
	w := &reachWalker{
		own:    n.pkg.Types,
		seen:   map[types.Type]reach{},
		visit:  func(obj *types.TypeName, how reach) bool { return visit(obj, how) },
		method: visible.has,
	}
	if offsetsMatter() {
		w.least = direct
	}

	object := func(obj types.Object, how reach) {
		if obj == nil {
			return
		}
		if p := obj.Pkg(); p != nil && p != n.pkg.Types && obj.Parent() == p.Scope() {
			visit(obj, how)
		}
		w.walk(obj.Type(), how)
	}
	info := n.pkg.TypesInfo
	pointees := pointees(info, n.pkg.Syntax)
	at := func(x ast.Expr) reach {
		if pointees[x] {
			return behindPointer
		}
		return direct
	}
	for id, obj := range info.Uses {
		object(obj, at(id))
	}
	for _, obj := range info.Defs {
		object(obj, direct)
	}
	for _, obj := range info.Implicits {
		object(obj, direct)
	}
	for x, tv := range info.Types {
		w.walk(tv.Type, at(x))
	}
	for _, inst := range info.Instances {
		w.walk(inst.Type, direct)
		for a := range inst.TypeArgs.Types() {
			w.walk(a, converted)
		}
	}
	for _, sel := range info.Selections {
		// For unsafe.Offsetof(p.f), the receiver is the struct, not the pointer.
		// So all fields count, and the offset depends on them.
		w.walk(sel.Recv(), direct)
		object(sel.Obj(), direct)
	}
	eachConverted(info, n.pkg.Syntax, func(t types.Type) { w.walk(t, converted) })
	for _, file := range n.pkg.Syntax {
		for _, spec := range file.Imports {
			if spec.Name != nil && spec.Name.Name == "." {
				path, _ := strconv.Unquote(spec.Path.Value)
				if imp := n.pkg.Imports[path]; imp != nil {
					reached[[2]string{imp.PkgPath, ""}] = direct
				}
			}
		}
	}
	if n.hasExternalExamples() {
		for _, d := range n.direct {
			if d.tracked {
				reached[[2]string{d.pkg.PkgPath, ""}] = direct
			}
		}
	}

	current := n.trackedPackages()
	for k, how := range reached {
		if k[1] != "" && reached[[2]string{k[0], ""}] != unreached {
			continue
		}
		u := use{Path: k[0], Name: k[1], Private: how >= direct}
		if u.Digest, ok = n.digestUse(current, u, visible); !ok {
			return nil, false // a variant of the package, which records do not cover
		}
		uses = append(uses, u)
	}
	slices.SortFunc(uses, func(a, b use) int {
		return strings.Compare(a.Path+" "+a.Name, b.Path+" "+b.Name)
	})
	return uses, true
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

// trackedPackages returns the tracked transitive imports by path.
func (n *node) trackedPackages() map[string]*node {
	byPath := map[string]*node{}
	n.closure.each(func(i int) {
		if d := n.e.nodes[i]; d.tracked {
			byPath[d.pkg.PkgPath] = d
		}
	})
	return byPath
}

func (n *node) digestUse(current map[string]*node, u use, visible *visibleMethods) (cache.Digest, bool) {
	d := current[u.Path]
	if d == nil || d.err != nil {
		return cache.Digest{}, false
	}
	if u.Name == "" {
		return d.output, true
	}
	decls := d.summary.Decls
	if decls == nil {
		return cache.Digest{}, false
	}
	dd, ok := decls.Decls[u.Name]
	if !ok {
		return cache.Digest{}, false
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "%x\n", dd.Self)
	if u.Private {
		fmt.Fprintf(&b, "fields %x\n", dd.Fields)
	}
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
// declarations of tracked packages.
//
// A tracked package that is not imported directly appears here only if it has
// something to observe. A new one must not count by itself: a dependency update
// often adds some, and all packages above it would be linted again.
func (n *node) outside() cache.Digest {
	return n.covering("outside", func(*node) bool { return true })
}

// covering computes the digest of outside for the imports that counts selects.
func (n *node) covering(kind string, counts func(d *node) bool) cache.Digest {
	// A package that counts as a whole can import a tracked one. findUses does
	// not look into its types, so what they consist of counts as a whole too.
	behind := make(bitset, len(n.closure))
	n.closure.each(func(i int) {
		if d := n.e.nodes[i]; !d.tracked {
			behind.union(d.closure)
		}
	})

	var b bytes.Buffer
	n.closure.each(func(i int) {
		d := n.e.nodes[i]
		if !counts(d) {
			return
		}
		if !d.tracked {
			fmt.Fprintf(&b, "%s %x\n", d.pkg.ID, d.output)
			return
		}
		direct := slices.Contains(n.direct, d)
		if direct || d.summary.PackageFacts {
			fmt.Fprintf(&b, "package %s %x\n", d.pkg.PkgPath, d.summary.Package)
		}
		if direct && !d.inMainModule() {
			fmt.Fprintf(&b, "lookups %s %x\n", d.pkg.PkgPath, d.summary.Lookups)
		}
		if behind.has(i) || d.summary.Directives {
			fmt.Fprintf(&b, "whole %s %x\n", d.pkg.PkgPath, d.output)
		}
		if d.summary.Facts[sumTypes] != nil {
			fmt.Fprintf(&b, "%s %s %x\n", sumTypes, d.pkg.PkgPath, d.output)
		}
		if d.summary.Facts[interfaceCheck] != nil {
			fmt.Fprintf(&b, "%s %s %x\n", interfaceCheck, d.pkg.PkgPath, d.summary.Contracts)
		}
	})
	return digestOf(kind, b.Bytes())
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
	n.identifiers = rs.Identifiers
	outside := n.outside()
	current := n.trackedPackages()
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
			digest, ok := n.digestUse(current, u, visible)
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
	uses, ok := n.findUses(n.identifiers)
	if !ok {
		return
	}
	n.uses, n.usesOutside, n.usesKnown = uses, n.outside(), true
}
