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

// Each type T<n> is converted to an interface in one place. The value is always a
// variable, because T<n>(0) would be a conversion of its own.
const convertedSource = `package p

type (
	T1 int
	T2 int
	T3 int
	T4 int
	T5 int
	T6 int
	T7 int
	T8 int
	T9 int
	T10 int
	T11 int
	T12 int
	T13 int
	T14 int
	T15 int
	T16 int
	T17 int
	T18 int
	T19 int
	T20 int
	T21 int
	T22 int
	T23 int
	T24 int
	T25 int
	T26 int
	T27 int
	T28 int
	T29 int
	T30 int
	T31 int
	T32 int
	T33 int
	T34 int
	T35 int
	T36 int
)

var (
	t1 T1
	t2 T2
	t3 T3
	t4 T4
	t5 T5
	t6 T6
	t7 T7
	t8 T8
	t9 T9
	t10 T10
	t11 T11
	t12 T12
	t13 T13
	t14 T14
	t15 T15
	t16 T16
	t17 T17
	t18 T18
	t19 T19
	t20 T20
	t21 T21
	t22 T22
	t23 T23
	t24 T24
	t25 T25
	t26 T26
	t27 T27
	t28 T28
	t29 T29
	t30 T30
	t31 T31
	t32 T32
	t33 T33
	t34 T34
	t35 T35
	t36 T36
)

func (T21) Error() string { return "" }

type S struct{ F, G any }

var global any = t1

func take(any, ...any)   {}
func pair() (T2, T3)     { return t2, t3 }
func returned() (T22, T23) { return t22, t23 }
func assigned() (T34, T35) { return t34, t35 }

func results() (any, error) { return t20, t21 }
func through() (any, any)   { return returned() }

func inLiteral() func() any {
	return func() any { return t7 }
}

func all(ch chan any, m map[any]any, seq func(func(T31) bool)) {
	take(t4, t5, 1, t6)
	take(pair())
	var v any = t8
	v = t9
	var x, y any = t10, t11
	x, y = assigned()
	_ = S{F: t12}
	_ = S{t13, t14}
	_ = []any{t15}
	_ = [2]any{1: t16}
	_ = map[any]any{t17: t18}
	_ = []*S{{F: t19}}
	ch <- t24
	_ = m[t25]
	_ = v == t26
	switch v {
	case t27:
	}
	switch t36 {
	case v:
	}
	_ = append([]any{}, t28)
	_ = any(t29)
	for _, v = range []T30{} {
	}
	for v = range seq {
	}
	defer take(t32)
	_, _ = x, y
	panic(t33)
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
	require.Len(t, inSSA, 36, "the source has a conversion that the SSA form does not show")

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
