package lint

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/golangci/golangci-lint/v2/pkg/goanalysis"
)

// EnvBaseGOOS names the operating system that another process lints in full.
// Packages that are the same there are type checked but not linted.
const EnvBaseGOOS = "GCL_BASE_GOOS"

// EnvProcs tells a child of the platforms command how many lint processes share
// the machine. No other process sets it.
const EnvProcs = "GCL_PLATFORM_PROCS"

// WhileLoading is work to do while the go command lists the packages.
var WhileLoading func()

// trackLoad measures the go command and the decoding of its output.
func trackLoad() func() { return goanalysis.TrackSpan("load packages") }

// isTestMain is the rule of filterTestMainPackages for the main package that the
// go command generates for a test. The name of another directory can end in .test.
func isTestMain(pkg *packages.Package) bool {
	return pkg.Name == "main" && strings.HasSuffix(pkg.PkgPath, ".test")
}

// filesByDir returns the Go files of each package directory, tests included.
func filesByDir(pkgs []*packages.Package) map[string]string {
	names := map[string]map[string]bool{}
	for _, pkg := range pkgs {
		if isTestMain(pkg) {
			continue
		}
		for _, f := range pkg.GoFiles {
			dir := filepath.Dir(f)
			if names[dir] == nil {
				names[dir] = map[string]bool{}
			}
			names[dir][filepath.Base(f)] = true
		}
	}
	files := map[string]string{}
	for dir, set := range names {
		var list []string
		for name := range set {
			list = append(list, name)
		}
		slices.Sort(list)
		files[dir] = strings.Join(list, "\n")
	}
	return files
}

// startBaseFiles lists the files of the packages on the base system, or
// returns nil when this run is not relative to one.
func (l *PackageLoader) startBaseFiles(ctx context.Context) func() (map[string]string, error) {
	base := os.Getenv(EnvBaseGOOS)
	if base == "" || os.Getenv(EnvProcs) == "" {
		return nil
	}
	type listed struct {
		files map[string]string
		err   error
	}
	ch := make(chan listed, 1)
	go func() {
		pkgs, err := packages.Load(&packages.Config{
			Mode:       packages.NeedName | packages.NeedFiles,
			Tests:      l.cfg.Run.AnalyzeTests,
			Context:    ctx,
			BuildFlags: l.makeBuildFlags(),
			Env:        append(os.Environ(), "GOOS="+base),
		}, buildArgs(l.args)...)
		if err != nil {
			err = fmt.Errorf("list packages for %s: %w", base, err)
		}
		ch <- listed{filesByDir(pkgs), err}
	}()
	return func() (map[string]string, error) {
		defer goanalysis.TrackSpan("wait for base files")()
		r := <-ch
		return r.files, r.err
	}
}

// splitPlatform returns the packages to lint and marks the others for type
// checking only. A package is linted if its files differ from those on the base
// system, or those of anything in the main module that it imports. An import
// that the base run does not list counts as different.
func (l *PackageLoader) splitPlatform(pkgs []*packages.Package, base map[string]string) []*packages.Package {
	var all []*packages.Package
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		if pkg.Module != nil && pkg.Module.Main || slices.Contains(pkgs, pkg) {
			all = append(all, pkg) // imports first
		}
	})
	files := filesByDir(all)
	differs := map[*packages.Package]bool{}
	for _, pkg := range all {
		for _, f := range pkg.GoFiles {
			dir := filepath.Dir(f)
			if files[dir] != base[dir] {
				differs[pkg] = true
			}
		}
		for _, imp := range pkg.Imports {
			if differs[imp] {
				differs[pkg] = true
			}
		}
	}
	var lint, check []*packages.Package
	for _, pkg := range pkgs {
		if differs[pkg] {
			lint = append(lint, pkg)
		} else {
			check = append(check, pkg)
		}
	}
	l.log.Infof("Linting %d packages that differ from %s, type checking %d", len(lint), os.Getenv(EnvBaseGOOS), len(check))
	goanalysis.SetTypeCheckOnly(check)
	return lint
}
