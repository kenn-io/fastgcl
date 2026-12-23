package goanalysis

import (
	"go/ast"
	"go/build"
	"go/token"
	"go/types"
)

// reach says how a package gets to a type. It decides whether the private
// fields of a struct in another package count.
//
// A linter sees the size of a struct, whether it is comparable and whether it
// holds a lock, but only if the package has a value of the type. If it has only
// a pointer, a linter does not look at private fields, unless the pointer is
// converted: vet checks what Printf would print, and staticcheck what
// json.Marshal would write.
type reach uint8

const (
	unreached     reach = iota
	behindPointer       // private fields do not count
	direct              // there can be a value of the type
	converted           // a linter can look at everything that a value leads to
)

// isPrivate reports whether only the package that declares the struct type can
// observe the field through a pointer to the struct. An embedded field promotes
// others, and a field of another package tells what the type is derived from.
func isPrivate(f *types.Var, declaredIn *types.Package) bool {
	return !f.Exported() && !f.Embedded() && f.Pkg() == declaredIn
}

// withoutPrivate returns the struct without its private fields, and whether it
// has any.
func withoutPrivate(s *types.Struct, declaredIn *types.Package) (*types.Struct, bool) {
	var fields []*types.Var
	var tags []string
	for i := range s.NumFields() {
		if f := s.Field(i); !isPrivate(f, declaredIn) {
			fields, tags = append(fields, f), append(tags, s.Tag(i))
		}
	}
	return types.NewStruct(fields, tags), len(fields) < s.NumFields()
}

// offsetsMatter reports whether linters look at the offsets of fields behind a
// pointer. Two do on systems with 32 bits, where an atomic access to a field of
// 64 bits needs the right alignment.
func offsetsMatter() bool {
	sizes := types.SizesFor(build.Default.Compiler, build.Default.GOARCH)
	return sizes == nil || sizes.Sizeof(types.Typ[types.Uintptr]) < 8
}

// reachWalker finds the declarations that types lead to.
type reachWalker struct {
	own  *types.Package
	seen map[types.Type]reach
	// visit records a declaration and reports whether to go on with what it
	// consists of.
	visit func(obj *types.TypeName, how reach) bool
	// method reports whether a method of a type in another package counts.
	method func(name string) bool
	least  reach // direct if fields behind a pointer count too
}

func (w *reachWalker) walk(t types.Type, how reach) {
	how = max(how, w.least)
	if t == nil || w.seen[t] >= how {
		return
	}
	w.seen[t] = how

	params := func(list *types.TypeParamList) {
		for p := range list.TypeParams() {
			w.walk(p.Constraint(), how)
		}
	}
	args := func(list *types.TypeList) {
		for a := range list.Types() {
			w.walk(a, max(how, direct))
		}
	}
	switch t := t.(type) {
	case *types.Alias:
		args(t.TypeArgs())
		if w.visit(t.Obj(), how) {
			if o := t.Origin(); o != t {
				w.walk(o, how)
			} else {
				params(t.TypeParams())
				w.walk(t.Rhs(), how)
			}
		}
		w.walk(types.Unalias(t), how)
	case *types.Named:
		args(t.TypeArgs())
		if !w.visit(t.Obj(), how) {
			return
		}
		// An instance consists of its origin and the type arguments. Its own
		// fields can lead to exponentially many other instances.
		if o := t.Origin(); o != t {
			w.walk(o, how)
		} else {
			params(t.TypeParams())
			w.contents(t, how)
		}
		for m := range t.Methods() {
			if t.Obj().Pkg() == w.own || w.method(m.Name()) {
				w.walk(m.Type(), direct)
			}
		}
	case *types.Pointer:
		if _, ok := types.Unalias(t.Elem()).(*types.Named); ok && how != converted {
			how = behindPointer
		}
		w.walk(t.Elem(), how)
	case *types.Slice:
		w.walk(t.Elem(), how)
	case *types.Array:
		w.walk(t.Elem(), how)
	case *types.Chan:
		w.walk(t.Elem(), how)
	case *types.Map:
		w.walk(t.Key(), how)
		w.walk(t.Elem(), how)
	case *types.Struct:
		for f := range t.Fields() {
			w.walk(f.Type(), how)
		}
	case *types.Tuple:
		for v := range t.Variables() {
			w.walk(v.Type(), how)
		}
	case *types.Signature:
		params(t.TypeParams())
		w.walk(t.Params(), how)
		w.walk(t.Results(), how)
	case *types.Interface:
		for m := range t.ExplicitMethods() {
			w.walk(m.Type(), how)
		}
		for e := range t.EmbeddedTypes() {
			w.walk(e, how)
		}
	case *types.Union:
		for term := range t.Terms() {
			w.walk(term.Type(), how)
		}
	case *types.TypeParam:
		w.walk(t.Constraint(), how) // a value can have any type that this allows
	}
}

// contents goes on with what a defined type consists of.
func (w *reachWalker) contents(t *types.Named, how reach) {
	s, ok := t.Underlying().(*types.Struct)
	if !ok || how != behindPointer || t.Obj().Pkg() == w.own {
		w.walk(t.Underlying(), max(how, direct))
		return
	}
	for f := range s.Fields() {
		if !isPrivate(f, t.Obj().Pkg()) {
			w.walk(f.Type(), behindPointer)
		}
	}
}

// pointees returns the type expressions that follow a star, as in *a.T, and the
// identifiers in them that name the type.
func pointees(info *types.Info, files []*ast.File) map[ast.Expr]bool {
	found := map[ast.Expr]bool{}
	for _, file := range files {
		ast.Inspect(file, func(x ast.Node) bool {
			star, ok := x.(*ast.StarExpr)
			if !ok || !info.Types[star.X].IsType() {
				return true
			}
			switch t := star.X.(type) {
			case *ast.Ident:
				found[t] = true
			case *ast.SelectorExpr:
				found[t], found[t.Sel] = true, true
			}
			return true
		})
	}
	return found
}

// eachConverted calls f with the type of each expression that is converted to
// an interface, implicitly or not, and with both types of any other conversion.
// A literal of a struct that has only a pointer type counts as well. It may call f with more types, but it must not leave one out.
func eachConverted(info *types.Info, files []*ast.File, f func(types.Type)) {
	c := conversions{info: info, found: f}
	for _, file := range files {
		c.function(file, nil)
	}
}

type conversions struct {
	info  *types.Info
	found func(types.Type)
}

// assign handles a value of type from that is stored where to is expected.
func (c *conversions) assign(to, from types.Type) {
	if to != nil && from != nil && types.IsInterface(to) {
		c.found(from)
	}
}

// assignAll handles values for several targets. A single call can return them all.
func (c *conversions) assignAll(n int, to func(i int) types.Type, values []ast.Expr) {
	if len(values) == 1 && n > 1 {
		if tuple, ok := c.info.TypeOf(values[0]).(*types.Tuple); ok {
			for i := range min(n, tuple.Len()) {
				c.assign(to(i), tuple.At(i).Type())
			}
			return
		}
		// The value and the ok of a map index, a receive or a type assertion.
		c.assign(to(0), c.info.TypeOf(values[0]))
		return
	}
	for i := range min(n, len(values)) {
		c.assign(to(i), c.info.TypeOf(values[i]))
	}
}

// function handles the nodes below root that belong to a function with these
// results, and then the functions in it.
func (c *conversions) function(root ast.Node, results *types.Tuple) {
	ast.Inspect(root, func(x ast.Node) bool {
		if x == root {
			return true
		}
		switch x := x.(type) {
		case *ast.FuncDecl:
			// The length of an array in a signature can contain any expression.
			if x.Recv != nil {
				c.function(x.Recv, nil)
			}
			c.function(x.Type, nil)
			if f, ok := c.info.Defs[x.Name].(*types.Func); ok && x.Body != nil {
				c.function(x.Body, f.Signature().Results())
			}
			return false
		case *ast.FuncLit:
			c.function(x.Type, nil)
			c.function(x.Body, c.info.TypeOf(x).Underlying().(*types.Signature).Results())
			return false
		case *ast.ReturnStmt:
			if results != nil {
				c.assignAll(results.Len(), func(i int) types.Type { return results.At(i).Type() }, x.Results)
			}
		case *ast.CallExpr:
			c.call(x)
		case *ast.AssignStmt:
			c.assignAll(len(x.Lhs), func(i int) types.Type { return c.info.TypeOf(x.Lhs[i]) }, x.Rhs)
		case *ast.ValueSpec:
			if x.Type != nil {
				to := c.info.TypeOf(x.Type)
				c.assignAll(len(x.Names), func(int) types.Type { return to }, x.Values)
			}
		case *ast.CompositeLit:
			c.literal(x)
		case *ast.SendStmt:
			c.eachTerm(c.info.TypeOf(x.Chan), func(t types.Type) {
				if ch, ok := t.(*types.Chan); ok {
					c.assign(ch.Elem(), c.info.TypeOf(x.Value))
				}
			})
		case *ast.IndexExpr:
			c.eachTerm(c.info.TypeOf(x.X), func(t types.Type) {
				if m, ok := t.(*types.Map); ok {
					c.assign(m.Key(), c.info.TypeOf(x.Index))
				}
			})
		case *ast.BinaryExpr:
			if x.Op == token.EQL || x.Op == token.NEQ {
				c.compare(x.X, x.Y)
			}
		case *ast.SwitchStmt:
			for _, clause := range x.Body.List {
				for _, value := range clause.(*ast.CaseClause).List {
					if x.Tag != nil {
						c.compare(x.Tag, value)
					}
				}
			}
		case *ast.RangeStmt:
			for _, to := range []ast.Expr{x.Key, x.Value} {
				if to != nil && x.Tok == token.ASSIGN {
					c.assign(c.info.TypeOf(to), c.info.TypeOf(x.X))
				}
			}
		}
		return true
	})
}

func (c *conversions) compare(x, y ast.Expr) {
	c.assign(c.info.TypeOf(x), c.info.TypeOf(y))
	c.assign(c.info.TypeOf(y), c.info.TypeOf(x))
}

func (c *conversions) call(call *ast.CallExpr) {
	all := func() {
		for _, arg := range call.Args {
			c.found(c.info.TypeOf(arg))
		}
	}
	fun := c.info.Types[ast.Unparen(call.Fun)]
	switch {
	case fun.IsType():
		c.found(fun.Type)
		all()
		return
	case fun.IsBuiltin():
		name := ""
		switch f := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			name = f.Name
		case *ast.SelectorExpr:
			name = f.Sel.Name
		}
		switch name {
		case "append":
			c.eachTerm(c.info.TypeOf(call), func(t types.Type) {
				if s, ok := t.(*types.Slice); ok && types.IsInterface(s.Elem()) {
					all()
				}
			})
		case "cap", "clear", "close", "complex", "copy", "imag", "len", "make", "max", "min", "new", "real", "recover":
			// They convert nothing.
		default:
			all()
		}
		return
	}
	c.eachTerm(fun.Type, func(t types.Type) {
		sig, ok := t.(*types.Signature)
		if !ok {
			return
		}
		params := sig.Params()
		to := func(i int) types.Type {
			if sig.Variadic() && i >= params.Len()-1 && !call.Ellipsis.IsValid() {
				if s, ok := params.At(params.Len() - 1).Type().Underlying().(*types.Slice); ok {
					return s.Elem()
				}
				return nil // append([]byte, string...)
			}
			if i >= params.Len() {
				return nil
			}
			return params.At(i).Type()
		}
		n := len(call.Args)
		if n == 1 {
			if tuple, ok := c.info.TypeOf(call.Args[0]).(*types.Tuple); ok {
				n = tuple.Len()
			}
		}
		c.assignAll(n, to, call.Args)
	})
}

func (c *conversions) literal(lit *ast.CompositeLit) {
	t := c.info.TypeOf(lit)
	if p, ok := t.Underlying().(*types.Pointer); ok {
		// The type of an inner literal can be left out, as in []*T{{}}. Nothing
		// else shows that there is a value of T.
		t = p.Elem()
		c.found(t)
	}
	c.eachTerm(t, func(t types.Type) {
		for i, value := range lit.Elts {
			var key ast.Expr
			if kv, ok := value.(*ast.KeyValueExpr); ok {
				key, value = kv.Key, kv.Value
			}
			from := c.info.TypeOf(value)
			switch t := t.(type) {
			case *types.Struct:
				if id, ok := key.(*ast.Ident); ok {
					if field := c.info.Uses[id]; field != nil {
						c.assign(field.Type(), from)
					}
				} else if i < t.NumFields() {
					c.assign(t.Field(i).Type(), from)
				}
			case *types.Array:
				c.assign(t.Elem(), from)
			case *types.Slice:
				c.assign(t.Elem(), from)
			case *types.Map:
				c.assign(t.Elem(), from)
				if key != nil {
					c.assign(t.Key(), c.info.TypeOf(key))
				}
			}
		}
	})
}

// eachTerm calls f with the underlying type of t, or with that of each type
// that a type parameter allows.
func (c *conversions) eachTerm(t types.Type, f func(types.Type)) {
	if t == nil {
		return
	}
	if _, ok := types.Unalias(t).(*types.TypeParam); !ok {
		f(t.Underlying())
		return
	}
	seen := map[types.Type]bool{}
	var visit func(t types.Type)
	visit = func(t types.Type) {
		if seen[t] {
			return
		}
		seen[t] = true
		switch u := t.Underlying().(type) {
		case *types.Interface:
			for e := range u.EmbeddedTypes() {
				visit(e)
			}
		case *types.Union:
			for term := range u.Terms() {
				visit(term.Type())
			}
		default:
			f(u)
		}
	}
	visit(t)
}
