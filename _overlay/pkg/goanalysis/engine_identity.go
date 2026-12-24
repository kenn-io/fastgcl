package goanalysis

import (
	"fmt"
	"go/types"
	"strconv"
	"strings"
)

// typeIdentity describes t so that different types have different
// descriptions. [types.TypeString] does not: it leaves out the package that an
// unexported field or method belongs to, which is part of the type.
//
// Defined types appear by name. What they consist of belongs to the digest of
// their own declaration.
func typeIdentity(t types.Type) string {
	var w identityWriter
	w.typ(t)
	return w.String()
}

// exactIdentity describes t so that types have the same description only if
// they are identical now. typeIdentity writes the names of aliases and embedded
// interfaces, whose own declarations can change. This holds for the types of
// values. Constraints still name what they embed.
func exactIdentity(t types.Type) string {
	w := identityWriter{exact: true, seen: map[*types.Interface]int{}}
	w.typ(t)
	return w.String()
}

type identityWriter struct {
	strings.Builder
	exact bool // see exactIdentity

	// seen holds the interfaces written so far. Each is written once, because
	// methods can lead to one along many paths, or back to it: the compiler
	// rejects type I interface{ Next() interface{ I } }, but go/types does not.
	seen map[*types.Interface]int
}

// member writes the name of a field or method.
func (w *identityWriter) member(obj types.Object) {
	if !obj.Exported() && obj.Pkg() != nil {
		w.WriteString(strconv.Quote(obj.Pkg().Path()) + ".")
	}
	w.WriteString(obj.Name())
}

func (w *identityWriter) name(obj *types.TypeName, args *types.TypeList) {
	if p := obj.Pkg(); p != nil {
		w.WriteString(strconv.Quote(p.Path()) + ".")
	}
	w.WriteString(obj.Name())
	if args.Len() > 0 {
		w.WriteString("[")
		for a := range args.Types() {
			w.typ(a)
			w.WriteString(",")
		}
		w.WriteString("]")
	}
}

func (w *identityWriter) params(list *types.TypeParamList) {
	if list.Len() == 0 {
		return
	}
	w.WriteString("[")
	for p := range list.TypeParams() {
		w.WriteString(p.Obj().Name() + " ")
		w.typ(p.Constraint())
		w.WriteString(",")
	}
	w.WriteString("]")
}

func (w *identityWriter) tuple(t *types.Tuple) {
	w.WriteString("(")
	for v := range t.Variables() {
		// Linters read parameter names.
		w.WriteString(v.Name() + " ")
		w.typ(v.Type())
		w.WriteString(",")
	}
	w.WriteString(")")
}

func (w *identityWriter) typ(t types.Type) {
	switch t := t.(type) {
	case nil:
		w.WriteString("nil")
	case *types.Basic:
		w.WriteString(t.Name())
	case *types.Alias:
		if w.exact {
			w.typ(types.Unalias(t))
			return
		}
		w.WriteString("alias ")
		w.name(t.Obj(), t.TypeArgs())
	case *types.Named:
		w.name(t.Obj(), t.TypeArgs())
	case *types.TypeParam:
		fmt.Fprintf(w, "$%d %s", t.Index(), t.Obj().Name())
	case *types.Pointer:
		w.WriteString("*")
		w.typ(t.Elem())
	case *types.Slice:
		w.WriteString("[]")
		w.typ(t.Elem())
	case *types.Array:
		fmt.Fprintf(w, "[%d]", t.Len())
		w.typ(t.Elem())
	case *types.Chan:
		fmt.Fprintf(w, "chan %d (", t.Dir())
		w.typ(t.Elem())
		w.WriteString(")")
	case *types.Map:
		w.WriteString("map[")
		w.typ(t.Key())
		w.WriteString("]")
		w.typ(t.Elem())
	case *types.Struct:
		w.WriteString("struct{")
		for i := range t.NumFields() {
			f := t.Field(i)
			w.member(f)
			if f.Embedded() {
				w.WriteString(" embedded")
			}
			w.WriteString(" ")
			w.typ(f.Type())
			w.WriteString(" " + strconv.Quote(t.Tag(i)) + ";")
		}
		w.WriteString("}")
	case *types.Tuple:
		w.tuple(t)
	case *types.Signature:
		w.WriteString("func")
		w.params(t.TypeParams())
		w.tuple(t.Params())
		if t.Variadic() {
			w.WriteString("...")
		}
		w.tuple(t.Results())
	case *types.Interface:
		w.WriteString("interface{")
		if t.IsImplicit() {
			w.WriteString("implicit;")
		}
		if w.exact && t.IsMethodSet() {
			if i, ok := w.seen[t]; ok {
				fmt.Fprintf(w, "same as %d}", i)
				return
			}
			w.seen[t] = len(w.seen)
			for m := range t.Methods() { // embedded ones included
				w.member(m)
				w.typ(m.Type())
				w.WriteString(";")
			}
			w.WriteString("}")
			return
		}
		for m := range t.ExplicitMethods() {
			w.member(m)
			w.typ(m.Type())
			w.WriteString(";")
		}
		for e := range t.EmbeddedTypes() {
			w.WriteString("embeds ")
			w.typ(e)
			w.WriteString(";")
		}
		w.WriteString("}")
	case *types.Union:
		for term := range t.Terms() {
			fmt.Fprintf(w, "|%t ", term.Tilde())
			w.typ(term.Type())
		}
	default:
		panic(fmt.Sprintf("unknown type %T", t))
	}
}
