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
}
