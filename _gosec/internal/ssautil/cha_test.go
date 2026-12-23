package ssautil

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

const program = `package p

type reader interface{ read() int }

type store interface {
	reader
	get(int) string
	put(int, string)
	drop()
}

type byValue struct{}

func (byValue) read() int       { return 1 }
func (byValue) get(int) string  { return "" }
func (byValue) put(int, string) {}
func (byValue) drop()           {}

type byPointer struct{ n int }

func (p *byPointer) read() int       { return p.n }
func (p *byPointer) get(int) string  { return "" }
func (p *byPointer) put(int, string) {}
func (p *byPointer) drop()           {}

// mixed implements store only through a pointer.
type mixed struct{}

func (mixed) read() int        { return 2 }
func (mixed) get(int) string   { return "" }
func (*mixed) put(int, string) {}
func (*mixed) drop()           {}

// partial has two of the methods, and one with another signature.
type partial struct{}

func (partial) get(int) string { return "" }
func (partial) read() int      { return 3 }
func (partial) put(string)     {}

type embedded struct{ *byPointer }

type box[T any] struct{ v T }

func (b *box[T]) read() int { return 4 }

func use(s store, r reader) int {
	s.put(1, s.get(2))
	s.drop()
	defer s.drop()
	go s.put(3, "")
	get := s.get
	_ = get(4)
	return s.read() + r.read()
}

func double(n int) int { return 2 * n }
func half(n int) int   { return n / 2 }

func apply(f func(int) int, n int) int { return f(n) }

func run() int {
	total := 0
	add := func(n int) int { total += n; return total }
	for _, s := range []store{byValue{}, &byPointer{}, &mixed{}, embedded{&byPointer{}}} {
		total += use(s, &box[int]{})
	}
	total += use(byValue{}, partial{}) + partial.read(partial{}) + len("x")
	return apply(double, 1) + apply(half, 2) + apply(add, 3)
}
`

type call struct {
	caller *ssa.Function
	site   ssa.CallInstruction
	callee *ssa.Function
}

func calls(g *callgraph.Graph) (map[call]int, map[*ssa.Function]bool) {
	found, functions := map[call]int{}, map[*ssa.Function]bool{}
	for f, n := range g.Nodes {
		functions[f] = true
		for _, e := range n.Out {
			found[call{e.Caller.Func, e.Site, e.Callee.Func}]++
		}
	}
	return found, functions
}

func TestSameCallGraph(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", program, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, err := ssautil.BuildPackage(&types.Config{}, fset, types.NewPackage("p", "p"), []*ast.File{file}, ssa.InstantiateGenerics)
	if err != nil {
		t.Fatal(err)
	}
	cha.CallGraph(pkg.Prog) // the first call can create wrapper functions
	want, wantFunctions := calls(cha.CallGraph(pkg.Prog))
	got, gotFunctions := calls(chaCallGraph(pkg.Prog))

	for f := range wantFunctions {
		if !gotFunctions[f] {
			t.Errorf("function %s is missing", f)
		}
	}
	for c, n := range want {
		if got[c] != n {
			t.Errorf("%s calls %s %d times at %s, want %d", c.caller, c.callee, got[c], c.site, n)
		}
	}
	if len(got) != len(want) || len(gotFunctions) != len(wantFunctions) {
		t.Errorf("got %d calls and %d functions, want %d and %d", len(got), len(gotFunctions), len(want), len(wantFunctions))
	}

	callees := map[string]bool{}
	for c := range want {
		if c.site.Common().IsInvoke() {
			callees[c.callee.String()] = true
		}
	}
	for _, f := range []string{"(p.byValue).get", "(*p.byPointer).get", "(*p.mixed).put", "(p.partial).read"} {
		if !callees[f] {
			t.Errorf("the program does not call %s through an interface, so it tests too little", f)
		}
	}
	if callees["(p.partial).get"] {
		t.Error("partial does not implement store")
	}
}
