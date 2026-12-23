package main

// golangciVersion is the release the overlay is written for.
const golangciVersion = "v2.15.0"

const golangciModule = "github.com/golangci/golangci-lint/v2"

// removed lists the golangci-lint files that the overlay replaces: its package
// loader, action scheduler, fact inheritance and issue cache.
var removed = []string{
	"pkg/goanalysis/runner.go",
	"pkg/goanalysis/runner_action.go",
	"pkg/goanalysis/runner_action_cache.go",
	"pkg/goanalysis/runner_action_test.go",
	"pkg/goanalysis/runner_checker.go",
	"pkg/goanalysis/runner_loadingpackage.go",
	"pkg/goanalysis/runners_cache.go",
}

// edit replaces text that must occur exactly once. A release that changes the
// text fails the build instead of silently dropping the change.
type edit struct {
	file, old, new string
}

// optional names plugins whose edits only save time. The user picks the version,
// so one that the edits do not fit is used as it is.
var optional = map[string]bool{nilawayModule: true}

const nilawayModule = "go.uber.org/nilaway"

// edits holds the small changes to existing files, by module.
var edits = map[string][]edit{
	golangciModule: {
		{
			// Types come from source, so nothing needs compiling.
			"pkg/lint/linter/config.go",
			"packages.NeedDeps | packages.NeedExportFile | packages.NeedTypesSizes",
			"packages.NeedDeps | packages.NeedTypesSizes",
		},
		{
			// Only results of linted packages depend on go.mod, see goanalysis.engine.
			"pkg/commands/run.go",
			"	b.WriteString(goModSalt)\n\n	cache.SetSalt(b)\n",
			"\n	cache.SetSalt(b)\n	cache.SetGoMod(goModSalt, goModSettings())\n",
		},
		{
			"pkg/commands/run.go",
			"func (c *runCommand) execute(_ *cobra.Command, _ []string) {\n",
			"func (c *runCommand) execute(_ *cobra.Command, _ []string) {\n	tuneGC()\n	defer c.writeStats()\n\n",
		},
		{
			"pkg/commands/root.go",
			"		newRunCommand(log, info).cmd,\n",
			"		newRunCommand(log, info).cmd,\n		newPlatformsCommand(),\n		newStatsCommand(),\n",
		},
		{
			"pkg/lint/package.go",
			"	loadMode := findLoadMode(linters)\n",
			"	loadMode := findLoadMode(linters)\n	defer trackLoad()()\n	baseFiles := l.startBaseFiles(ctx)\n",
		},
		{
			"pkg/lint/package.go",
			"	return pkgs, l.filterDuplicatePackages(pkgs), nil\n",
			`	deduplicatedPkgs = l.filterDuplicatePackages(pkgs)
	if baseFiles != nil {
		base, err := baseFiles()
		if err != nil {
			return nil, nil, err
		}
		deduplicatedPkgs = l.splitPlatform(deduplicatedPkgs, base)
	}

	return pkgs, deduplicatedPkgs, nil
`,
		},
		{
			// On a second platform there may be nothing to lint.
			"pkg/lint/context.go",
			"	if len(deduplicatedPkgs) == 0 {",
			"	if len(pkgs) == 0 {",
		},
		{
			"pkg/goformatters/analyzer.go",
			"				output, err := formatter.Format(position.Filename, input)\n",
			`				clean := goanalysis.NewCleanFile(formatter.Name(), position.Filename, input)
				if clean.Known() {
					continue
				}

				output, err := formatter.Format(position.Filename, input)
`,
		},
		{
			"pkg/goformatters/analyzer.go",
			"diff output %q: %w\", formatter.Name(), patch, err)\n					}\n				}\n",
			"diff output %q: %w\", formatter.Name(), patch, err)\n					}\n				} else {\n					clean.Save()\n				}\n",
		},
		{
			"pkg/lint/lintersdb/builder_plugin_module.go",
			"		customLinter := goanalysis.NewLinter(",
			"		goanalysis.MarkPlugin(newPlugin, analyzers)\n		customLinter := goanalysis.NewLinter(",
		},
		{
			"pkg/lint/lintersdb/builder_plugin_go.go",
			"	customLinter := goanalysis.NewLinter(",
			"	goanalysis.MarkPlugin(nil, analyzers)\n	customLinter := goanalysis.NewLinter(",
		},
		{
			// This parses every file of every run, and only line directives matter.
			// The scanner accepts them in these two forms.
			"pkg/result/processors/filename_unadjuster.go",
			"	syntax, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)\n",
			`	src, err := os.ReadFile(filename)
	if err != nil || !bytes.Contains(src, []byte("//line ")) && !bytes.Contains(src, []byte("/*line ")) {
		return
	}
	syntax, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
`,
		},
		{"pkg/result/processors/filename_unadjuster.go", "import (\n", "import (\n	\"bytes\"\n"},
		{"pkg/result/processors/filename_unadjuster.go", "	\"slices\"\n", "	\"os\"\n	\"slices\"\n"},
		{
			// Loading the rules type checks a part of the standard library. The go
			// command keeps this process waiting meanwhile.
			"pkg/golinters/gocritic/gocritic.go",
			"type goCriticWrapper struct {\n",
			"// LoadRules prepares the rules that come with gocritic. Later calls return the\n// result of the first one.\nvar LoadRules = sync.OnceValue(checkers.InitEmbeddedRules)\n\ntype goCriticWrapper struct {\n",
		},
		{"pkg/golinters/gocritic/gocritic.go", "err := checkers.InitEmbeddedRules()", "err := LoadRules()"},
		{
			"pkg/commands/run.go",
			"	lintCtx, err := c.contextBuilder.Build(",
			"	if enabled, err := c.dbManager.GetEnabledLintersMap(); err == nil && enabled[\"gocritic\"] != nil {\n		lint.WhileLoading = func() { _ = gocritic.LoadRules() } // gocritic reports the error\n	}\n\n	lintCtx, err := c.contextBuilder.Build(",
		},
		{
			"pkg/commands/run.go",
			"	\"github.com/golangci/golangci-lint/v2/pkg/goanalysis/load\"\n",
			"	\"github.com/golangci/golangci-lint/v2/pkg/goanalysis/load\"\n	\"github.com/golangci/golangci-lint/v2/pkg/golinters/gocritic\"\n",
		},
		{
			"pkg/lint/package.go",
			"	l.prepareBuildContext()\n",
			"	l.prepareBuildContext()\n	if WhileLoading != nil {\n		go WhileLoading()\n	}\n",
		},
		{
			"pkg/result/processors/nolint_filter.go",
			"	return filterIssuesErr(issues, p.shouldPassIssue)\n",
			"	p.files = p.readNolintFiles(issues)\n	defer func() { p.files = nil }()\n	return filterIssuesErr(issues, p.shouldPassIssue)\n",
		},
		{"pkg/result/processors/nolint_filter.go", "	fileCache      map[string]*fileData\n", "	fileCache      map[string]*fileData\n	files          map[string]nolintFile\n"},
		{
			"pkg/result/processors/nolint_filter.go",
			`	// Don't use cached AST because they consume a lot of memory on large projects.
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, issue.FilePath(), nil, parser.ParseComments)
	if err != nil {
		// Don't report error because it's already must be reporter by typecheck or go/analysis.
		return fd
	}

	fd.ignoredRanges = p.buildIgnoredRangesForFile(f, fset, issue.FilePath())
`,
			"	fd.ignoredRanges = p.addNolintFile(p.files[issue.FilePath()])\n",
		},
		{"pkg/result/processors/nolint_filter.go", "	\"go/parser\"\n", ""},
		{
			// Collect the files, then format them in parallel.
			"pkg/goformat/runner.go",
			"	return filepath.Walk(root, func(path string, f fs.FileInfo, err error) error {\n",
			"	var files []string\n	err := filepath.Walk(root, func(path string, f fs.FileInfo, err error) error {\n",
		},
		{
			"pkg/goformat/runner.go",
			`		//nolint:gosec // See explanation below.
		// ` + "`path` contains the `root` but when using `r, err := os.OpenRoot(root)`, this part is not inside the file tree of `r`." + `
		// ` + "`filepath.Rel()` can be used but it seems overkill in the context and doesn't work well with a file." + `
		in, err := os.Open(path)
		if err != nil {
			return err
		}

		defer func() { _ = in.Close() }()

		return c.process(path, stdout, in)
	})
}
`,
			`		files = append(files, path)
		return nil
	})
	if err != nil {
		return err
	}
	return c.processFiles(files, stdout)
}
`,
		},
		{"pkg/goformat/runner.go", "	return os.WriteFile(path, output, perms)\n", "	return writeFile(stdout, path, output, perms)\n"},
		{"pkg/goformat/runner.go", "	exitCode int\n", "	exitCode atomic.Int32\n"},
		{"pkg/goformat/runner.go", "		c.exitCode = 1\n", "		c.exitCode.Store(1)\n"},
		{"pkg/goformat/runner.go", "	return c.exitCode\n", "	return int(c.exitCode.Load())\n"},
		{"pkg/goformat/runner.go", "	\"strings\"\n\n	\"github.com/alecthomas", "	\"strings\"\n	\"sync/atomic\"\n\n	\"github.com/alecthomas"},
		{
			"pkg/golinters/revive/revive.go",
			"		WithContextSetter(func(lintCtx *linter.Context) {\n",
			"		WithContextSetter(func(lintCtx *linter.Context) {\n			lint.NewImporter = goanalysis.StdImporter\n\n",
		},
	},
	"codeberg.org/polyfloyd/go-errorlint": {
		{
			// Few expressions are calls of fmt.Errorf, and naming a type is slow.
			"errorlint/lint.go",
			`		if t.Type.String() != "error" {
			continue
		}
		call, ok := isFmtErrorfCallExpr(info, expr)
		if !ok {
			continue
		}
`,
			`		call, ok := isFmtErrorfCallExpr(info, expr)
		if !ok {
			continue
		}
		if t.Type.String() != "error" {
			continue
		}
`,
		},
		{"errorlint/analysis.go", "	nodeParent := map[ast.Node]ast.Node{}\n", "	nodeParent := make(map[ast.Node]ast.Node, 2*len(pass.TypesInfo.Types))\n"},
	},
	"github.com/ccojocar/zxcvbn-go": {
		{
			// The keyboard is the same for every password.
			"entropy/entropyCalculator.go",
			"		s = float64(len(adjacency.BuildQwerty().Graph))\n		d = adjacency.BuildQwerty().CalculateAvgDegree()\n",
			"		s, d = qwertyKeys, qwertyDegree\n",
		},
		{
			"entropy/entropyCalculator.go",
			"func SpatialEntropy(match match.Match, turns int, shiftCount int) float64 {\n",
			`func SpatialEntropy(match match.Match, turns int, shiftCount int) float64 {
	qwertyKeys, qwertyDegree := qwerty()
`,
		},
		{
			"entropy/entropyCalculator.go",
			"// RepeatEntropy calculates",
			`var qwerty = sync.OnceValues(func() (keys, degree float64) {
	g := adjacency.BuildQwerty()
	return float64(len(g.Graph)), g.CalculateAvgDegree()
})

// RepeatEntropy calculates`,
		},
		{"entropy/entropyCalculator.go", "import (\n", "import (\n	\"sync\"\n"},
	},
	"github.com/mgechev/revive": {
		{
			"lint/package.go",
			"// Package represents",
			`// NewImporter returns the importer used to type check a package.
// A driver that already has the types can replace it.
var NewImporter = importer.Default

// Package represents`,
		},
		{"lint/package.go", "Importer: importer.Default(),", "Importer: NewImporter(),"},
	},
	"github.com/ashanbrown/forbidigo/v2": {
		{
			// Most expressions are a name, or two names around a dot. The printer
			// is needed only if a selector continues on another line.
			"forbidigo/forbidigo.go",
			"	buf := new(bytes.Buffer)\n	if err := printer.Fprint(buf, v.runConfig.Fset, node); err != nil {\n",
			`	switch n := node.(type) {
	case *ast.Ident:
		return n.Name
	case *ast.SelectorExpr:
		if x, ok := n.X.(*ast.Ident); ok && n.Sel.Pos() == x.End()+1 {
			return x.Name + "." + n.Sel.Name
		}
	}
	buf := new(bytes.Buffer)
	if err := printer.Fprint(buf, v.runConfig.Fset, node); err != nil {
`,
		},
		{
			// Only debug output needs the position of every expression.
			"forbidigo/forbidigo.go",
			"type visitor struct {\n",
			`type lazyPosition struct {
	fset *token.FileSet
	pos  token.Pos
}

func (p lazyPosition) String() string { return p.fset.Position(p.pos).String() }

type visitor struct {
`,
		},
		{
			"forbidigo/forbidigo.go",
			"match %v, package %q\", v.runConfig.Fset.Position(node.Pos()),",
			"match %v, package %q\", lazyPosition{v.runConfig.Fset, node.Pos()},",
		},
		{
			"forbidigo/forbidigo.go",
			"	location := v.runConfig.Fset.Position(node.Pos())\n",
			"	location := lazyPosition{v.runConfig.Fset, node.Pos()}\n",
		},
		{"forbidigo/forbidigo.go", "selectorText, typeAndValue.Type.String(), srcText", "selectorText, typeAndValue.Type, srcText"},
		{"forbidigo/forbidigo.go", "selectorText, object.Type().String(), srcText", "selectorText, object.Type(), srcText"},
	},
	"github.com/securego/gosec/v2": {
		{
			// cha.CallGraph asks for each method of an interface again which types
			// implement all of it. With a large interface, that takes longer than
			// all other linters together.
			"internal/ssautil/package_analysis_cache.go",
			"		c.callGraph = cha.CallGraph(c.ssa.SrcFuncs[0].Prog)\n",
			"		c.callGraph = chaCallGraph(c.ssa.SrcFuncs[0].Prog)\n",
		},
		{
			"internal/ssautil/package_analysis_cache.go",
			"	\"golang.org/x/tools/go/callgraph/cha\"\n",
			"	\"golang.org/x/tools/go/ssa\"\n	\"golang.org/x/tools/go/ssa/ssautil\"\n	\"golang.org/x/tools/go/types/typeutil\"\n",
		},
		{"internal/ssautil/package_analysis_cache.go", "import (\n", "import (\n	\"go/types\"\n"},
		{
			"internal/ssautil/package_analysis_cache.go",
			"// PackageAnalysisCache stores",
			`// chaCallGraph returns the same graph as cha.CallGraph of golang.org/x/tools,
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

// PackageAnalysisCache stores`,
		},
	},
	"github.com/sanposhiho/wastedassign/v2": {
		{
			// The instructions left after removing all visited ones are the rest.
			"wastedassign.go",
			"			for _, ist := range bl.Instrs {\n				blCopy.Instrs = rmInstrFromInstrs(blCopy.Instrs, ist)\n",
			"			for i, ist := range bl.Instrs {\n				blCopy.Instrs = bl.Instrs[i+1:]\n",
		},
	},
	"honnef.co/go/tools": {
		{
			// All patterns need an argument that calls fmt.Sprintf.
			"simple/s1038/s1038.go",
			"	fn := func(node ast.Node) {\n		fmtPrintf(node)\n",
			`	fn := func(node ast.Node) {
		if !slices.ContainsFunc(node.(*ast.CallExpr).Args, callsSprintf) {
			return
		}
		fmtPrintf(node)
`,
		},
		{
			"simple/s1038/s1038.go",
			"func run(pass *analysis.Pass) (any, error) {\n",
			`func callsSprintf(arg ast.Expr) bool {
	call, ok := ast.Unparen(arg).(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		return fun.Name == "Sprintf"
	case *ast.SelectorExpr:
		return fun.Sel.Name == "Sprintf"
	}
	return false
}

func run(pass *analysis.Pass) (any, error) {
`,
		},
		{"simple/s1038/s1038.go", "import (\n", "import (\n	\"slices\"\n"},
		{
			"unused/unused.go",
			"	objects map[types.Object]NodeID\n",
			"	objects map[types.Object]NodeID\n	// objectpath.For sorts the whole package scope on every call; an Encoder does it once.\n	paths objectpath.Encoder\n",
		},
		{"unused/unused.go", "objPath, _ := objectpath.For(obj)", "objPath, _ := g.paths.For(obj)"},
	},
	// For each package, NilAway merges what it inferred about all imports.
	// Nearly all of that time went to hashing sites and to copying the result.
	nilawayModule: {
		{
			// Equal sites share one pointer, which is cheap to hash and compare.
			"inference/primitive.go",
			"type primitiveSite struct {\n",
			`type primitiveSite = *siteInfo

var (
	sitesMu sync.RWMutex
	sites   = map[siteInfo]*siteInfo{}
)

// uniqueSite returns the one pointer that stands for all sites equal to s.
func uniqueSite(s siteInfo) primitiveSite {
	sitesMu.RLock()
	p := sites[s]
	sitesMu.RUnlock()
	if p != nil {
		return p
	}
	sitesMu.Lock()
	defer sitesMu.Unlock()
	if p := sites[s]; p != nil {
		return p
	}
	p = &s
	sites[s] = p
	return p
}

type siteInfo struct {
`,
		},
		{"inference/primitive.go", "func (s *primitiveSite) String() string {", "func (s *siteInfo) String() string {"},
		{"inference/primitive.go", "	return primitiveSite{\n", "	return uniqueSite(siteInfo{\n"},
		{"inference/primitive.go", "		Position:   position,\n	}\n", "		Position:   position,\n	})\n"},
		{"inference/primitive.go", "	\"slices\"\n", "	\"slices\"\n	\"sync\"\n"},
		{
			"inference/inferred_map.go",
			"	return gob.NewDecoder(s2.NewReader(buf)).Decode(&i.mapping)\n",
			`	if err := gob.NewDecoder(s2.NewReader(buf)).Decode(&i.mapping); err != nil {
		return err
	}
	for _, p := range i.mapping.Pairs {
		p.Key = uniqueSite(*p.Key)
		if v, ok := p.Value.(*UndeterminedVal); ok {
			for _, edges := range []*orderedmap.OrderedMap[primitiveSite, primitiveFullTrigger]{v.Implicants, v.Implicates} {
				if edges == nil {
					continue
				}
				for _, e := range edges.Pairs {
					e.Key = uniqueSite(*e.Key)
				}
			}
		}
	}
	return nil
`,
		},
		{
			// The ranges come from a map. In a random order they look changed to
			// every importer.
			"diagnostic/nolint.go",
			"	// Import all nolint ranges from upstream.\n",
			`	slices.SortFunc(ranges, func(a, b Range) int {
		return cmp.Or(strings.Compare(a.Filename, b.Filename), cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
	})

	// Import all nolint ranges from upstream.
`,
		},
		{"diagnostic/nolint.go", "import (\n", "import (\n	\"cmp\"\n"},
		{
			// Edges are only ever appended, so the first ones stay a valid copy.
			"inference/inferred_value.go",
			`		out := orderedmap.New[primitiveSite, primitiveFullTrigger]()
		for _, p := range s.Pairs {
			site, trigger := p.Key, p.Value
			out.Store(site, trigger)
		}
		return out
`,
			`		n := len(s.Pairs)
		return &orderedmap.OrderedMap[primitiveSite, primitiveFullTrigger]{Pairs: s.Pairs[:n:n]}
`,
		},
		{
			"inference/inferred_value.go",
			"		for _, p := range newMap.Pairs {\n",
			"		for _, p := range newMap.Pairs[len(oldMap.Pairs):] { // the others are the old ones\n",
		},
		{
			// Most sites have few edges. Looking through them beats a map.
			"util/orderedmap/orderedmap.go",
			"	return &OrderedMap[K, V]{inner: make(map[K]*Pair[K, V])}\n}\n",
			`	return &OrderedMap[K, V]{}
}

// maxScan is the largest number of pairs that are searched without a map.
const maxScan = 8

func (m *OrderedMap[K, V]) find(key K) *Pair[K, V] {
	if len(m.Pairs) <= maxScan {
		for _, p := range m.Pairs {
			if p.Key == key {
				return p
			}
		}
		return nil
	}
	m.rehydrate()
	return m.inner[key]
}
`,
		},
		{
			"util/orderedmap/orderedmap.go",
			"	m.rehydrate()\n\n	if p := m.inner[key]; p != nil {\n		return p.Value\n	}\n",
			"	if p := m.find(key); p != nil {\n		return p.Value\n	}\n",
		},
		{
			"util/orderedmap/orderedmap.go",
			"	m.rehydrate()\n\n	if p := m.inner[key]; p != nil {\n		return p.Value, true\n	}\n",
			"	if p := m.find(key); p != nil {\n		return p.Value, true\n	}\n",
		},
		{
			"util/orderedmap/orderedmap.go",
			"	m.rehydrate()\n\n	if p := m.inner[key]; p != nil {\n		p.Value = value\n",
			"	if p := m.find(key); p != nil {\n		p.Value = value\n",
		},
		{
			"util/orderedmap/orderedmap.go",
			"	m.inner[key] = p\n",
			"	if len(m.Pairs) > maxScan+1 {\n		m.inner[key] = p\n	}\n",
		},
	},
}
