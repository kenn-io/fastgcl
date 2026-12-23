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
