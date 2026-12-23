package ssautil

import (
	"go/types"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
	"golang.org/x/tools/go/types/typeutil"
)

// chaCallGraph returns the same graph as cha.CallGraph of golang.org/x/tools,
// but asks only once whether a type implements an interface.
func chaCallGraph(prog *ssa.Program) *callgraph.Graph {
	fns := ssautil.AllFunctions(prog)
	var bySignature typeutil.Map // of []*ssa.Function
	methods := map[string][]*ssa.Function{}
	for f := range fns {
		if f.Signature.Recv() == nil {
			if f.Name() == "init" && f.Synthetic == "package initializer" {
				continue // never called through a value
			}
			same, _ := bySignature.At(f.Signature).([]*ssa.Function)
			bySignature.Set(f.Signature, append(same, f))
		} else if obj := f.Object(); obj != nil {
			id := obj.(*types.Func).Id()
			methods[id] = append(methods[id], f)
		}
	}

	type pair struct {
		elem    types.Type // each method has its own pointer type, so use what it points to
		pointer bool
		iface   *types.Interface
	}
	known := map[pair]bool{}
	implements := func(t types.Type, iface *types.Interface) bool {
		key := pair{elem: t, iface: iface}
		if p, ok := t.(*types.Pointer); ok {
			key.elem, key.pointer = p.Elem(), true
		}
		yes, ok := known[key]
		if !ok {
			yes = types.Implements(t, iface)
			known[key] = yes
		}
		return yes
	}
	type abstract struct {
		iface *types.Interface
		id    string
	}
	concrete := map[abstract][]*ssa.Function{}
	callees := func(call *ssa.CallCommon) []*ssa.Function {
		if !call.IsInvoke() {
			if _, ok := call.Value.(*ssa.Builtin); ok {
				return nil
			}
			same, _ := bySignature.At(call.Signature()).([]*ssa.Function)
			return same
		}
		key := abstract{call.Value.Type().Underlying().(*types.Interface), call.Method.Id()}
		found, ok := concrete[key]
		if !ok {
			for _, f := range methods[key.id] {
				if implements(f.Signature.Recv().Type(), key.iface) {
					found = append(found, f)
				}
			}
			concrete[key] = found
		}
		return found
	}

	graph := callgraph.New(nil)
	for f := range fns {
		caller := graph.CreateNode(f)
		for _, b := range f.Blocks {
			for _, instr := range b.Instrs {
				site, ok := instr.(ssa.CallInstruction)
				if !ok {
					continue
				}
				if g := site.Common().StaticCallee(); g != nil {
					callgraph.AddEdge(caller, site, graph.CreateNode(g))
					continue
				}
				for _, g := range callees(site.Common()) {
					callgraph.AddEdge(caller, site, graph.CreateNode(g))
				}
			}
		}
	}
	return graph
}
