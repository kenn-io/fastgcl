package goanalysis

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/scanner"
	"go/types"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"

	"github.com/golangci/golangci-lint/v2/internal/cache"
	"github.com/golangci/golangci-lint/v2/internal/errorutil"
	"github.com/golangci/golangci-lint/v2/internal/x/tools/driverutil"
	"github.com/golangci/golangci-lint/v2/pkg/goutil"
)

const unsafePkgName = "unsafe"

// https://github.com/golang/go/blob/go1.23.8/src/internal/types/errors/codes.go#L1484
const tooNew = 151

func stack() []byte { return debug.Stack() }

func platform() string {
	return fmt.Sprintf("%s/%s cgo=%t %s %x", build.Default.GOOS, build.Default.GOARCH, build.Default.CgoEnabled, runtime.Version(), cache.System())
}

// action applies one analyzer to one package.
type action struct {
	n           *node
	a           *analysis.Analyzer
	deps        []*action
	done        chan struct{}
	result      any
	err         error
	diagnostics []analysis.Diagnostic
	facts       map[factKey]analysis.Fact
	pass        *analysis.Pass
}

func (n *node) onCPU(f func()) {
	waiting := time.Now()
	n.e.cpu <- struct{}{}
	defer func() { <-n.e.cpu }()
	n.trackWait("cpu", waiting)
	f()
}

// analyze type checks the package from source and runs its analyzers.
// It calls factsDone as soon as importers can proceed, which is before the
// analyzers that only produce findings end.
func (n *node) analyze(factsDone func()) {
	pkg := n.pkg

	if n.e.loadMode >= LoadModeTypesInfo {
		if err := n.loadImports(); err != nil {
			n.err = err
			return
		}
	}

	n.onCPU(func() { n.err = n.checkSource(n.e.loadMode, true) })
	n.analyzed = true
	if n.err == nil && (len(pkg.Errors) != 0 || pkg.IllTyped) {
		n.err = illTyped(pkg)
	}
	if n.err != nil {
		return
	}
	if n.e.loadMode >= LoadModeTypesInfo {
		n.identifiers, n.interfaceNames = n.scanSource()
		n.directives = n.hasDirectives()
	}

	actions := map[*analysis.Analyzer]*action{}
	var all []*action
	var add func(a *analysis.Analyzer) *action
	add = func(a *analysis.Analyzer) *action {
		if act := actions[a]; act != nil {
			return act
		}
		act := &action{n: n, a: a, done: make(chan struct{})}
		actions[a] = act
		for _, req := range a.Requires {
			act.deps = append(act.deps, add(req))
		}
		if len(a.FactTypes) > 0 {
			act.facts = map[factKey]analysis.Fact{}
		}
		all = append(all, act)
		return act
	}
	for _, a := range n.factAnalyzers() {
		add(a)
	}
	if n.initial {
		for _, a := range n.e.analyzers {
			add(a)
		}
	}

	var wg sync.WaitGroup
	for _, act := range all {
		wg.Go(act.run)
	}

	n.facts = map[*analysis.Analyzer]*factSet{}
	for _, a := range n.factAnalyzers() {
		act := actions[a]
		<-act.done
		n.facts[a] = &factSet{n: n, m: act.facts}
		if act.err != nil && n.err == nil {
			n.err = act.err
		}
	}
	factsDone()
	wg.Wait()

	for _, act := range all {
		if act.err != nil && n.err == nil {
			n.err = act.err
		}
		act.result, act.deps = nil, nil
		if act.pass != nil {
			// Linters keep passes to attribute their findings to a package.
			*act.pass = analysis.Pass{}
			act.pass = nil
		}
	}
	n.actions = actions

	// Importers and reports need only the types.
	pkg.Syntax, pkg.TypesInfo = nil, nil
}

func (act *action) run() {
	defer close(act.done)
	for _, d := range act.deps {
		<-d.done
		if d.err != nil {
			act.err = d.err
			return
		}
	}
	act.n.onCPU(func() {
		act.n.e.sw.TrackStage(act.a.Name, func() {
			act.n.e.trackAnalyzer(act.a.Name, act.n.track("run analyzers", act.exec))
		})
	})
}

func (act *action) exec() {
	defer func() {
		if p := recover(); p != nil {
			act.n.e.log.Errorf("%s: panic during analysis: %v, %s", act.a.Name, p, stack())
			act.err = errorutil.NewPanicError(fmt.Sprintf("%s: package %q (isInitialPkg: %t): %v",
				act.a.Name, act.n.pkg.Name, act.n.initial, p), stack())
		}
	}()

	pkg := act.n.pkg
	inputs := make(map[*analysis.Analyzer]any, len(act.deps))
	for _, d := range act.deps {
		inputs[d.a] = d.result
	}
	module := &analysis.Module{} // possibly empty (non nil) in go/analysis drivers.
	if pkg.Module != nil {
		module = analysisModuleFromPackagesModule(pkg.Module)
	}

	pass := &analysis.Pass{
		Analyzer:     act.a,
		Fset:         pkg.Fset,
		Files:        pkg.Syntax,
		OtherFiles:   pkg.OtherFiles,
		IgnoredFiles: pkg.IgnoredFiles,
		Pkg:          pkg.Types,
		TypesInfo:    pkg.TypesInfo,
		TypesSizes:   pkg.TypesSizes,
		TypeErrors:   pkg.TypeErrors,
		Module:       module,

		ResultOf:          inputs,
		Report:            func(d analysis.Diagnostic) { act.diagnostics = append(act.diagnostics, d) },
		ImportObjectFact:  act.importObjectFact,
		ExportObjectFact:  act.exportObjectFact,
		ImportPackageFact: act.importPackageFact,
		ExportPackageFact: act.exportPackageFact,
		AllObjectFacts:    act.allObjectFacts,
		AllPackageFacts:   act.allPackageFacts,
	}
	pass.ReadFile = driverutil.CheckedReadFile(pass, os.ReadFile)
	act.pass = pass

	act.n.e.passMu.Lock()
	act.n.e.passToPkg[pass] = pkg
	act.n.e.passMu.Unlock()

	result, err := act.a.Run(pass)
	// Help detect (disallowed) calls after Run.
	pass.ExportObjectFact, pass.ExportPackageFact = nil, nil
	if err != nil {
		act.err = fmt.Errorf("%s: %w", act.a.Name, err)
		return
	}
	if got, want := reflect.TypeOf(result), act.a.ResultType; got != want {
		act.err = fmt.Errorf("internal error: on package %s, analyzer %s returned a result of type %v, but declared ResultType %v",
			pkg.PkgPath, act.a, got, want)
		return
	}
	act.result = result
	for i := range act.diagnostics {
		url, err := driverutil.ResolveURL(act.a, act.diagnostics[i])
		if err != nil {
			act.err = err
			return
		}
		act.diagnostics[i].URL = url
	}
}

// loadImports makes the types of every direct import available.
func (n *node) loadImports() error {
	var wg sync.WaitGroup
	for _, d := range n.direct {
		wg.Go(func() { _ = d.ensureTypes() })
	}
	wg.Wait()
	for _, d := range n.direct {
		if err := d.ensureTypes(); err != nil {
			return err
		}
	}
	return nil
}

// ensureTypes makes the types that importers of a digested package see
// available as n.exported.
func (n *node) ensureTypes() error {
	n.loadTypes.Do(func() {
		if n.typesErr = n.loadImports(); n.typesErr != nil {
			return
		}
		n.onCPU(func() {
			defer n.loaded.Store(true)
			read := func() (found bool) {
				n.track("read types", func() { found = n.readTypes() })
				return found
			}
			if read() {
				return
			}
			if !n.analyzed {
				n.typesErr = n.checkSource(n.e.loadMode, false)
				if n.typesErr == nil && !n.pkg.IllTyped {
					n.saveTypes()
					if read() {
						return
					}
				}
			}
			n.exported = n.pkg.Types
		})
	})
	return n.typesErr
}

func (n *node) readTypes() bool {
	raw := n.typesBlob
	n.typesBlob = nil
	if n.declaresSumType() {
		return false
	}
	if raw == nil {
		var err error
		if raw, err = n.e.cache.GetBlob(n.subkey("types")); err != nil {
			return false
		}
	}
	view := map[string]*types.Package{}
	n.closure.each(func(i int) {
		d := n.e.nodes[i]
		if d.exported != nil {
			view[d.pkg.PkgPath] = d.exported
		}
	})
	pkg, err := gcexportdata.Read(bytes.NewReader(raw), n.pkg.Fset, view, n.pkg.PkgPath)
	if err != nil {
		debugf("types of %s: %s", n.pkg.PkgPath, err)
		return false
	}
	n.exported = pkg
	n.e.byTypes.Store(pkg, n)
	return true
}

func (n *node) setTypes(pkg *types.Package) {
	n.pkg.Types = pkg
	n.e.byTypes.Store(pkg, n)
}

// checkSource parses and type checks the package. Without bodies it skips
// function bodies, which is enough for importers.
func (n *node) checkSource(loadMode LoadMode, bodies bool) error {
	pkg := n.pkg
	mode := parser.SkipObjectResolution
	if bodies {
		mode = parser.ParseComments
	}
	pkg.Syntax = make([]*ast.File, 0, len(pkg.CompiledGoFiles))
	n.track("parse", func() {
		for _, file := range pkg.CompiledGoFiles {
			f, err := parser.ParseFile(pkg.Fset, file, nil, mode)
			if err != nil {
				pkg.Errors = append(pkg.Errors, n.convertError(err)...)
				continue
			}
			pkg.Syntax = append(pkg.Syntax, f)
		}
	})
	if len(pkg.Errors) != 0 {
		pkg.IllTyped = true
		n.setTypes(types.NewPackage(pkg.PkgPath, pkg.Name))
		return nil
	}
	if loadMode < LoadModeTypesInfo {
		return nil
	}

	// Call NewPackage directly with explicit name.
	// This avoids skew between golist and go/types when the files'
	// package declarations are inconsistent.
	n.setTypes(types.NewPackage(pkg.PkgPath, pkg.Name))
	pkg.IllTyped = true

	if bodies {
		pkg.TypesInfo = &types.Info{
			Types:        make(map[ast.Expr]types.TypeAndValue),
			Instances:    make(map[*ast.Ident]types.Instance),
			Defs:         make(map[*ast.Ident]types.Object),
			Uses:         make(map[*ast.Ident]types.Object),
			Implicits:    make(map[ast.Node]types.Object),
			Selections:   make(map[*ast.SelectorExpr]*types.Selection),
			Scopes:       make(map[ast.Node]*types.Scope),
			FileVersions: make(map[*ast.File]string),
		}
	}

	goVersion, err := goutil.CleanRuntimeVersion()
	if err != nil {
		return err
	}
	if pkg.Module != nil && pkg.Module.GoVersion != "" {
		goVersion = "go" + strings.TrimPrefix(pkg.Module.GoVersion, "go")
	}

	tc := &types.Config{
		Importer: importerFunc(func(path string) (*types.Package, error) {
			switch path {
			case unsafePkgName:
				return types.Unsafe, nil
			case "C":
				// go/packages doesn't tell us that cgo preprocessing
				// failed. When we subsequently try to parse the package,
				// we'll encounter the raw C import.
				return nil, errors.New("cgo preprocessing failed")
			}
			imp := pkg.Imports[path]
			if imp == nil {
				return nil, nil
			}
			if len(imp.Errors) > 0 {
				return nil, imp.Errors[0]
			}
			return n.e.byPkg[imp].exported, nil
		}),
		Error: func(err error) {
			pkg.Errors = append(pkg.Errors, n.convertError(err)...)
		},
		GoVersion:        goVersion,
		Sizes:            types.SizesFor(build.Default.Compiler, build.Default.GOARCH),
		IgnoreFuncBodies: !bodies,
	}
	stage := "check types"
	if !bodies {
		stage = "check declarations"
	}
	n.track(stage, func() {
		// Errors are recorded by tc.Error.
		_ = types.NewChecker(tc, pkg.Fset, pkg.Types, pkg.TypesInfo).Files(pkg.Syntax)
	})

	pkg.IllTyped = len(pkg.Errors) != 0
	for _, d := range n.direct {
		pkg.IllTyped = pkg.IllTyped || d.pkg.IllTyped
	}
	if !bodies {
		pkg.Syntax = nil
	}
	return nil
}

func (n *node) convertError(err error) []packages.Error {
	switch err := err.(type) {
	case packages.Error:
		return []packages.Error{err}

	case *os.PathError:
		return []packages.Error{{Pos: err.Path + ":1", Msg: err.Err.Error(), Kind: packages.ParseError}}

	case scanner.ErrorList:
		var errs []packages.Error
		for _, e := range err {
			errs = append(errs, packages.Error{Pos: e.Pos.String(), Msg: e.Msg, Kind: packages.ParseError})
		}
		return errs

	case types.Error:
		// https://github.com/golang/go/blob/go1.23.8/src/go/types/api.go#L52-L57
		if int(reflect.ValueOf(err).FieldByName("go116code").Int()) == tooNew {
			panic(err.Msg)
		}
		return []packages.Error{{Pos: err.Fset.Position(err.Pos).String(), Msg: err.Msg, Kind: packages.TypeError}}

	default:
		n.e.log.Warnf("Internal error: error %q (%T) without position", err, err)
		return []packages.Error{{Pos: "-", Msg: err.Error(), Kind: packages.UnknownError}}
	}
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func analysisModuleFromPackagesModule(mod *packages.Module) *analysis.Module {
	if mod == nil {
		return nil
	}
	var modErr *analysis.ModuleError
	if mod.Error != nil {
		modErr = &analysis.ModuleError{Err: mod.Error.Err}
	}
	return &analysis.Module{
		Path:      mod.Path,
		Version:   mod.Version,
		Replace:   analysisModuleFromPackagesModule(mod.Replace),
		Time:      mod.Time,
		Main:      mod.Main,
		Indirect:  mod.Indirect,
		Dir:       mod.Dir,
		GoMod:     mod.GoMod,
		GoVersion: mod.GoVersion,
		Error:     modErr,
	}
}
