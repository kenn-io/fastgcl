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
			"unused/unused.go",
			"	objects map[types.Object]NodeID\n",
			"	objects map[types.Object]NodeID\n	// objectpath.For sorts the whole package scope on every call; an Encoder does it once.\n	paths objectpath.Encoder\n",
		},
		{"unused/unused.go", "objPath, _ := objectpath.For(obj)", "objPath, _ := g.paths.For(obj)"},
	},
}
