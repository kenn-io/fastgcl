package goanalysis

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// Each type T<n> is converted to an interface in another way.
const convertedSource = `package p

type (
	T1 int; T2 int; T3 int; T4 int; T5 int; T6 int; T7 int; T8 int; T9 int; T10 int
	T11 int; T12 int; T13 int; T14 int; T15 int; T16 int; T17 int; T18 int; T19 int; T20 int
	T21 int; T22 int; T23 int; T24 int; T25 int; T26 int; T27 int; T28 int; T29 int; T30 int
	T31 int; T32 int; T33 int
)

func (T21) Error() string { return "" }

type S struct{ F any; G any }

var global any = T1(0)

func take(any, ...any) {}
func pair() (T2, T3)   { return 0, 0 }
func generic[X any](x X) { take(x) }
func slices[E any, L ~[]E](l L) L { return l }

func results(b bool) (any, error) {
	if b {
		return T20(0), T21(0)
	}
	return nil, nil
}

func through() (any, any) { return both() }

func both() (T22, T23) { return 0, 0 }

func all(ch chan any, m map[any]any, seq func(func(T31) bool)) {
	take(T4(0), T5(0), 1, T6(0))
	take(pair())
	func(...any) {}(T7(0))
	var v any = T8(0)
	v = T9(0)
	var x, y any = T10(0), T11(0)
	x, y = both()
	_ = S{F: T12(0)}
	_ = S{T13(0), T14(0)}
	_ = []any{T15(0)}
	_ = [2]any{1: T16(0)}
	_ = map[any]any{T17(0): T18(0)}
	_ = []*S{{F: T19(0)}}
	ch <- T24(0)
	_ = m[T25(0)]
	_ = v == T26(0)
	switch v {
	case T27(0):
	}
	_ = append([]any{}, T28(0))
	_ = any(T29(0))
	for _, v = range []T30{} {
	}
	for v = range seq {
	}
	defer take(T32(0))
	_, _ = x, y
	generic(0)
	_ = slices([]any{})
	panic(T33(0))
}
`

// The SSA form has an instruction for each conversion to an interface.
func TestEachConvertedFindsWhatSSAConverts(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", convertedSource, parser.SkipObjectResolution)
	require.NoError(t, err)
	files := []*ast.File{file}
	pkg, info, err := ssautil.BuildPackage(&types.Config{}, fset, types.NewPackage("p", "p"), files, 0)
	require.NoError(t, err)

	inSSA := map[string]bool{}
	for f := range ssautil.AllFunctions(pkg.Prog) {
		for _, block := range f.Blocks {
			for _, instr := range block.Instrs {
				if m, ok := instr.(*ssa.MakeInterface); ok {
					if named, ok := m.X.Type().(*types.Named); ok {
						inSSA[named.Obj().Name()] = true
					}
				}
			}
		}
	}
	require.Len(t, inSSA, 33, "the source has a conversion that the SSA form does not show")

	found := map[string]bool{}
	w := reachWalker{seen: map[types.Type]reach{}, method: func(string) bool { return false }, visit: func(obj *types.TypeName, how reach) bool {
		if how == converted {
			found[obj.Name()] = true
		}
		return true
	}}
	eachConverted(info, files, func(t types.Type) { w.walk(t, converted) })
	for name := range inSSA {
		assert.True(t, found[name], "missed the conversion of %s", name)
	}
}
