package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// binary is the linter under test. FASTGCL_BINARY skips building it.
var binary = os.Getenv("FASTGCL_BINARY")

// source is the patched tree of the binary, if this test built it.
var source string

func TestMain(m *testing.M) {
	os.Exit(func() int {
		if binary == "" {
			dir, err := os.MkdirTemp("", "fastgcl-test-")
			if err != nil {
				panic(err)
			}
			defer os.RemoveAll(dir)
			b := builder{work: dir, main: filepath.Join(dir, "golangci-lint"), cfg: &config{Name: "gcl", Destination: dir, Plugins: []plugin{{
				Module:  "go.uber.org/nilaway",
				Import:  "go.uber.org/nilaway/cmd/gclplugin",
				Version: "v0.0.0-20261202182446-ebc0be1f5d12",
			}, {
				Module:  "go.kenn.io/kit",
				Import:  "go.kenn.io/kit/lint/gclplugin",
				Version: "v0.71.0",
			}}}}
			if err := b.build(context.Background()); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			binary, source = filepath.Join(dir, "gcl"), b.main
		}
		return m.Run()
	}())
}

type module struct {
	t          *testing.T
	dir, cache string
	env        []string
}

const lintConfig = `version: "2"
linters:
  default: none
  enable: [errcheck, govet, staticcheck, unused, revive, modernize]
issues: {max-issues-per-linter: 0, max-same-issues: 0, uniq-by-line: false}
formatters:
  enable: [gofumpt, gci]
`

func newModule(t *testing.T, files map[string]string) *module {
	t.Helper()
	m := &module{t: t, dir: t.TempDir(), cache: t.TempDir()}
	m.write(map[string]string{"go.mod": "module example.com/m\n\ngo 1.27\n", ".golangci.yml": lintConfig})
	m.write(files)
	return m
}

func (m *module) write(files map[string]string) {
	m.t.Helper()
	for name, content := range files {
		path := filepath.Join(m.dir, name)
		require.NoError(m.t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(m.t, os.WriteFile(path, []byte(content), 0o644))
	}
}

type report struct {
	findings []string
	analyzed []string // packages of the module that were not cached
}

var analyzed = regexp.MustCompile(`analyze (example\.com/m\S*(?: \[[^\]]*\])?) key`)

func (m *module) runWith(cache string, args ...string) report {
	m.t.Helper()
	out := filepath.Join(m.t.TempDir(), "report.json")
	args = append([]string{"run", "-v", "--allow-parallel-runners", "--output.json.path", out}, args...)
	cmd := exec.CommandContext(m.t.Context(), binary, append(args, "./...")...)
	cmd.Dir = m.dir
	cmd.Env = append(os.Environ(), "GOLANGCI_LINT_CACHE="+cache, "GL_DEBUG=goanalysis", "GOFLAGS=", "GOWORK=off")
	cmd.Env = append(cmd.Env, m.env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		require.Equal(m.t, 1, exit.ExitCode(), "linter failed:\n%s", stderr.String())
	} else {
		require.NoError(m.t, err)
	}

	r := readReport(m.t, out)
	for _, match := range analyzed.FindAllStringSubmatch(stderr.String(), -1) {
		r.analyzed = append(r.analyzed, match[1])
	}
	slices.SortFunc(r.analyzed, cmp.Compare)
	return r
}

// readReport reads the findings of a JSON report.
func readReport(t *testing.T, path string) report {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var parsed struct {
		Issues []struct {
			FromLinter, Text string
			Pos              struct {
				Filename     string
				Line, Column int
			}
		}
	}
	require.NoError(t, json.Unmarshal(data, &parsed))
	var r report
	for _, i := range parsed.Issues {
		r.findings = append(r.findings, fmt.Sprintf("%s:%d:%d %s: %s", i.Pos.Filename, i.Pos.Line, i.Pos.Column, i.FromLinter, i.Text))
	}
	slices.Sort(r.findings)
	return r
}

// lint runs with the module's cache and checks the findings against a run
// with an empty cache.
func (m *module) lint() report {
	m.t.Helper()
	r := m.runWith(m.cache)
	require.Equal(m.t, m.runWith(m.t.TempDir()).findings, r.findings, "incremental and cold findings differ")
	return r
}

func (r report) requireFinding(t *testing.T, parts ...string) {
	t.Helper()
	require.True(t, slices.ContainsFunc(r.findings, func(f string) bool {
		return !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(f, p) })
	}), "no finding with %q in:\n%s", parts, strings.Join(r.findings, "\n"))
}

// chain is a module where c imports b and b imports a.
func chain() map[string]string {
	return map[string]string{
		"a/a.go": `// Package a is the bottom.
package a

import "fmt"

// T is a value.
type T struct{ N int }

// Existing is there from the start.
func (T) Existing() {}

// Do does it.
func Do() {}

// Logf logs.
func Logf(format string, args ...any) { _, _ = format, args }

// Get returns a T.
func Get() T { return T{N: helper()} }

func helper() int { fmt.Print(); return 1 }
`,
		"b/b.go": `// Package b is the middle.
package b

import "example.com/m/a"

// Wrap returns a value of a.
func Wrap() a.T { a.Do(); return a.Get() }
`,
		"c/c.go": `// Package c is the top.
package c

import (
	"example.com/m/a"
	"example.com/m/b"
)

// Use uses both.
func Use() int {
	a.Logf("%d", "text")
	return b.Wrap().N
}
`,
	}
}

func edited(files map[string]string, name, old, new string) map[string]string {
	if strings.Count(files[name], old) != 1 {
		panic("edit does not apply: " + old)
	}
	return map[string]string{name: strings.Replace(files[name], old, new, 1)}
}

func TestIncrementalRunsMatchColdRuns(t *testing.T) {
	const a, b, c = "example.com/m/a", "example.com/m/b", "example.com/m/c"
	tests := []struct {
		name     string
		edit     [3]string
		analyzed []string
		finding  []string
	}{
		{"unchanged", [3]string{"a/a.go", "type T", "type T"}, nil, nil},
		{"function body", [3]string{"a/a.go", "return 1", "return 2"}, []string{a}, nil},
		{"moved declarations", [3]string{"a/a.go", "// T is", "\n\n// T is"}, []string{a}, nil},
		{"unexported declaration", [3]string{"a/a.go", "func helper", "func extra() {}\n\nfunc helper"}, []string{a}, []string{"a.go", "unused", "extra"}},
		{"exported declaration", [3]string{"a/a.go", "// Get", "// New is new.\nfunc New() {}\n\n// Get"}, []string{a}, nil},
		{"result added", [3]string{"a/a.go", "func Do() {}", "func Do() error { return nil }"}, []string{a, b}, []string{"b.go", "errcheck"}},
		{"field type reaches indirect importer", [3]string{"a/a.go", "struct{ N int }", "struct{ N, M int }"}, []string{a, b, c}, nil},
		// Both importers reach T, but do not mention this method.
		{"method nobody mentions", [3]string{"a/a.go", "// Get", "// Frobnicate it.\nfunc (T) Frobnicate() {}\n\n// Get"}, []string{a}, nil},
		{"method with a name that linters know", [3]string{"a/a.go", "// Get", "// Format it.\nfunc (T) Format() {}\n\n// Get"}, []string{a, b, c}, nil},
		// The API stays the same in these two. Only an analysis fact changes.
		{"printf wrapper fact", [3]string{"a/a.go", "{ _, _ = format, args }", "{ fmt.Printf(format, args...) }"}, []string{a, c}, []string{"c.go", "printf", "wrong type"}},
		{"deprecated package", [3]string{"a/a.go", "// Package a is the bottom.", "// Package a is the bottom.\n//\n// Deprecated: use another."}, []string{a, b, c}, []string{"b.go", "SA1019", "a is deprecated"}},
		{"deprecation fact", [3]string{"a/a.go", "// Do does it.", "// Do does it.\n//\n// Deprecated: do not."}, []string{a, b}, []string{"b.go", "SA1019"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			files := chain()
			m := newModule(t, files)
			m.lint()
			m.write(edited(files, tt.edit[0], tt.edit[1], tt.edit[2]))
			r := m.lint()
			assert.Equal(t, tt.analyzed, r.analyzed)
			if tt.finding != nil {
				r.requireFinding(t, tt.finding...)
			}

			// Undoing the edit finds the first results again.
			m.write(files)
			assert.Empty(t, m.lint().analyzed)
		})
	}
}

// Generated code can name its template as the source. Findings are about the Go
// file.
func TestLineDirectivesKeepTheGoFile(t *testing.T) {
	const body = `package a

import "os"

// Remove removes it.
func Remove() { os.Remove("x") }
`
	for name, directive := range map[string]string{"line comment": "//line a.tmpl:40\n", "block comment": "/*line a.tmpl:40:1*/ "} {
		t.Run(name, func(t *testing.T) {
			m := newModule(t, map[string]string{"a/a.go": directive + body})
			line := 6 + strings.Count(directive, "\n")
			m.lint().requireFinding(t, fmt.Sprintf("a/a.go:%d:", line), "errcheck")
		})
	}
}

const sumTypeConfig = `version: "2"
linters:
  default: none
  enable: [gochecksumtype, errcheck]
`

// The linter compares a type switch with all variants of the type. The importer
// that has the switch neither names a new variant nor can it, if the variant is
// not exported.
func TestSumTypesOfImports(t *testing.T) {
	const get = "func Get()"
	files := map[string]string{
		".golangci.yml": sumTypeConfig,
		"shape/shape.go": `package shape

//sumtype:decl
type Shape interface{ sealed() }

type Circle struct{}

func (Circle) sealed() {}

func Get() Shape { return Circle{} }
`,
		"other/other.go": "package other\n\nfunc Do() {}\n",
		"use/use.go": `package use

import (
	"example.com/m/other"
	"example.com/m/shape"
)

func Use() {
	other.Do()
	switch shape.Get().(type) {
	case shape.Circle:
	}
}
`,
	}
	for _, name := range []string{"Square", "square"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newModule(t, files)
			assert.Empty(t, m.lint().findings)

			m.write(edited(files, "other/other.go", "func Do() {}", "func Do() {}\n\nfunc New() {}"))
			r := m.lint()
			assert.Empty(t, r.findings)
			assert.Equal(t, []string{"example.com/m/other"}, r.analyzed, "nothing that use needs has changed")

			m.write(edited(files, "shape/shape.go", get, "type "+name+" struct{}\n\nfunc ("+name+") sealed() {}\n\n"+get))
			m.lint().requireFinding(t, "use.go", "gochecksumtype", "missing cases for "+name)

			// Interfaces are variants too, but the linter does not ask for them.
			m.write(edited(files, "shape/shape.go", get, "type "+name+" interface {\n\tShape\n\tmore()\n}\n\n"+get))
			assert.Empty(t, m.lint().findings)
		})
	}
}

func TestTypeErrorIsReportedUntilFixed(t *testing.T) {
	t.Parallel()
	files := chain()
	m := newModule(t, files)
	clean := m.lint()
	m.write(edited(files, "a/a.go", "return 1", `return "one"`))
	for range 2 {
		m.lint().requireFinding(t, "a.go", "typecheck")
	}
	m.write(files)
	assert.Equal(t, clean.findings, m.lint().findings)
}

// The go command builds b once more for a.test, because a_test.go is part of
// the package a that b imports there.
func TestVariantsForTestBinaries(t *testing.T) {
	t.Parallel()
	const variant = "example.com/m/b [example.com/m/a.test]"
	external := func(body string) string {
		return "package a_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/b\"\n)\n\nfunc TestWrap(t *testing.T) { " + body + " }\n"
	}
	files := chain()
	files["a/a_test.go"] = "package a\n\nimport \"testing\"\n\nfunc TestGet(t *testing.T) { Get() }\n"
	files["a/x_test.go"] = external("b.Wrap()")
	m := newModule(t, files)
	one := newModule(t, files)
	one.env = []string{"GOMAXPROCS=1"} // a package must not wait for one that cannot start
	r := m.lint()
	assert.Equal(t, r.findings, one.lint().findings)
	assert.Contains(t, r.analyzed, "example.com/m/b")
	assert.NotContains(t, r.analyzed, variant, "the test file adds nothing that b can see")

	m.write(edited(files, "a/a_test.go", "{ Get() }", "{ Get(); Do() }"))
	assert.Equal(t, []string{"example.com/m/a [example.com/m/a.test]"}, m.lint().analyzed)

	// A method added by a test file is visible through the variant of b.
	m.write(map[string]string{
		"a/a_test.go": files["a/a_test.go"] + "\n// Close is only there in tests.\nfunc (T) Close() error { return nil }\n",
		"a/x_test.go": external("b.Wrap().Close()"),
	})
	r = m.lint()
	assert.Contains(t, r.analyzed, variant)
	r.requireFinding(t, "x_test.go", "errcheck", "Close")

	// So is a fact about a declaration that test files do not touch.
	m.write(files)
	m.write(edited(files, "a/a.go", "// Do does it.", "// Do does it.\n//\n// Deprecated: do not."))
	r = m.lint()
	assert.Contains(t, r.analyzed, "example.com/m/b")
	r.requireFinding(t, "b.go", "SA1019")
}

func TestPlatforms(t *testing.T) {
	t.Parallel()
	files := chain()
	files["p/p.go"] = "// Package p varies.\npackage p\n"
	files["p/p_linux.go"] = "package p\n\n// F is F.\nfunc F() {}\n"
	files["p/p_windows.go"] = "package p\n\n// F is F.\nfunc F() {}\n"
	files["q/q.go"] = "// Package q uses p.\npackage q\n\nimport \"example.com/m/p\"\n\n// G is G.\nfunc G() { p.F() }\n"

	run := func(m *module) (string, int) {
		cmd := exec.CommandContext(t.Context(), binary, "platforms", "--goos", "linux,windows", "--", "./...")
		cmd.Dir = m.dir
		cmd.Env = append(os.Environ(), "GOLANGCI_LINT_CACHE="+m.cache, "GOFLAGS=", "GOWORK=off")
		out, err := cmd.CombinedOutput()
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return string(out), exit.ExitCode()
		}
		require.NoError(t, err)
		return string(out), 0
	}

	delete(files, "c/c.go") // it has a finding on every platform once edited
	m := newModule(t, files)
	out, code := run(m)
	require.Zero(t, code, out)

	m.write(map[string]string{"p/p_windows.go": files["p/p_windows.go"] + "\nfunc winOnly() {}\n"})
	for range 2 {
		out, code = run(m)
		assert.Equal(t, 1, code)
		assert.Contains(t, out, "p_windows.go:6:6: func winOnly is unused")
	}

	// q has the same files everywhere but does not build on Windows.
	m.write(map[string]string{"p/p_windows.go": "package p\n\n// F is F.\nfunc F(int) {}\n"})
	for range 2 {
		out, code = run(m)
		assert.Equal(t, 1, code)
		assert.Contains(t, out, "not enough arguments in call to p.F")
	}

	m.write(files)
	out, code = run(m)
	assert.Zero(t, code, out)
}

func TestStatsExplainWhyPackagesWereAnalyzed(t *testing.T) {
	t.Parallel()
	files := chain()
	m := newModule(t, files)
	lint := func() string {
		dir := t.TempDir()
		m.env = []string{"FASTGCL_STATS=" + dir, "GOOS=linux"}
		m.runWith(m.cache)
		return filepath.Join(dir, "linux.json")
	}
	compare := func(run, previous string) string {
		out, err := exec.CommandContext(t.Context(), binary, "stats", run, previous).CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	first := lint()

	m.write(edited(files, "a/a.go", "{ _, _ = format, args }", "{ fmt.Printf(format, args...) }"))
	second := lint()
	out := compare(second, first)
	assert.Regexp(t, `own files or settings +1 `, out)
	assert.Regexp(t, `imports only +1 `, out)
	// b imports a too, but does not call Logf.
	assert.Regexp(t, `example\.com/m/a +facts printf +true +1 +\S+ +1 +\S+ +0 `, out)
	assert.NotRegexp(t, `example\.com/m/a +api `, out)

	assert.NotContains(t, compare(lint(), second), "imports only")
}

func TestPlatformsWriteStatsForEachSystem(t *testing.T) {
	t.Parallel()
	files := chain()
	delete(files, "c/c.go")
	m := newModule(t, files)
	dir := filepath.Join(t.TempDir(), "stats")
	cmd := exec.CommandContext(t.Context(), binary, "platforms", "--goos", "linux,windows", "--", "./...")
	cmd.Dir = m.dir
	cmd.Env = append(os.Environ(), "GOLANGCI_LINT_CACHE="+m.cache, "GOFLAGS=", "GOWORK=off", "FASTGCL_STATS="+dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	for _, name := range []string{"linux.json", "linux.pprof", "windows.json", "windows.pprof"} {
		info, err := os.Stat(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.NotZero(t, info.Size(), name)
	}
}

func TestPatchFailsWhenUpstreamChanged(t *testing.T) {
	const module = "github.com/mgechev/revive"
	saved := edits[module]
	t.Cleanup(func() { edits[module] = saved })
	for name, file := range map[string]string{"text": "lint/package.go", "file": "lint/no_such_file.go"} {
		t.Run(name, func(t *testing.T) {
			edits[module] = []edit{{file, "no such text", ""}}
			b := builder{work: t.TempDir()}
			err := b.unpack(t.Context(), module, "v1.17.1", filepath.Join(b.work, "revive"))
			require.ErrorIs(t, err, errNoMatch)
			require.ErrorContains(t, err, "expected text 0 times")
		})
	}
}

func TestDependencyUpdateKeepsOtherPackagesCached(t *testing.T) {
	t.Parallel()
	files := chain()
	files["go.mod"] = "module example.com/m\n\ngo 1.27\n\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ./dep\n"
	files["dep/go.mod"] = "module example.com/dep\n\ngo 1.26\n"
	files["dep/dep.go"] = "// Package dep is a dependency.\npackage dep\n\n// Do does it.\nfunc Do() {}\n"
	files["d/d.go"] = "// Package d uses dep.\npackage d\n\nimport \"example.com/dep\"\n\n// Use uses it.\nfunc Use() { dep.Do() }\n"
	m := newModule(t, files)
	m.lint()
	m.write(edited(files, "go.mod", "v1.0.0", "v1.0.1"))
	m.write(edited(files, "dep/dep.go", "func Do() {}", "func Do() error { return nil }"))
	r := m.lint()
	assert.Equal(t, []string{"example.com/m/d"}, r.analyzed)
	r.requireFinding(t, "d.go", "errcheck")

	m.write(edited(files, "go.mod", "go 1.27", "go 1.26"))
	assert.Len(t, m.lint().analyzed, 4, "the Go version can change any finding")
}

const nilawayConfig = `version: "2"
linters:
  default: none
  enable: [nilaway]
  settings:
    custom:
      nilaway:
        type: module
        settings: {include-pkgs: example.com/m}
`

// NilAway tracks nil values across packages with large facts of its own.
func TestNilAwayFollowsFactsAcrossPackages(t *testing.T) {
	t.Parallel()
	files := chain()
	files[".golangci.yml"] = nilawayConfig
	files["a/a.go"] = "package a\n\n// T is T.\ntype T struct{ N int }\n\n// Get gets.\nfunc Get() *T { return &T{} }\n"
	files["b/b.go"] = "package b\n\nimport \"example.com/m/a\"\n\n// Wrap wraps.\nfunc Wrap() *a.T { return a.Get() }\n"
	files["c/c.go"] = "package c\n\nimport \"example.com/m/b\"\n\n// Use uses.\nfunc Use() int { return b.Wrap().N }\n"
	m := newModule(t, files)
	require.Empty(t, m.lint().findings)

	m.write(edited(files, "a/a.go", "return &T{}", "return nil"))
	m.lint().requireFinding(t, "nilaway", "Potential nil panic")

	m.write(files)
	assert.Empty(t, m.lint().findings)
}

// fewFilesAtOnce limits fmt to 16 files in flight, fewer than the tests have.
const fewFilesAtOnce = "GOMAXPROCS=2"

func TestFormatReportsFilesInOrder(t *testing.T) {
	t.Parallel()
	files := map[string]string{}
	var want []string
	for i := range 24 {
		name := fmt.Sprintf("p/f%03d.go", i)
		files[name] = "package p\n"
		if i%3 == 0 {
			files[name] = "package p\n\nvar  x" + fmt.Sprint(i) + " = 1\n"
			want = append(want, "diff "+name+".orig "+name)
		}
	}
	m := newModule(t, files)
	format := func(args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), binary, append([]string{"fmt"}, args...)...)
		cmd.Dir = m.dir
		cmd.Env = append(os.Environ(), fewFilesAtOnce)
		out, err := cmd.Output()
		return string(out), err
	}

	out, err := format("--diff", "./...")
	exit, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok, "fmt --diff found no differences: %v", err)
	assert.Equal(t, 1, exit.ExitCode())
	assert.Equal(t, want, regexp.MustCompile(`(?m)^diff .*$`).FindAllString(out, -1))

	_, err = format("./...")
	require.NoError(t, err)
	out, err = format("--diff", "./...")
	require.NoError(t, err)
	assert.Empty(t, out)

	// A file that does not parse stops the run after the files before it.
	m.write(map[string]string{"p/f012.go": "not go\n", "p/f003.go": "package p\n\nvar  y = 1\n", "p/f020.go": "package p\n\nvar  z = 1\n"})
	out, err = format("--diff", "./...")
	require.Error(t, err)
	assert.Contains(t, out, "f003.go")
	assert.NotContains(t, out, "f020.go")
}

// c does not call Frobnicate, but the method decides what its type switch and
// its conversion do.
func TestMethodThatImplementsAnInterface(t *testing.T) {
	t.Parallel()
	files := chain()
	files["i/i.go"] = "// Package i has an interface.\npackage i\n\n// F is one.\ntype F interface{ Frobnicate() }\n"
	files["c/c.go"] = `// Package c is the top.
package c

import (
	"example.com/m/b"
	"example.com/m/i"
)

// Is reports whether the value is an i.F.
func Is() bool {
	var v any = b.Wrap()
	_, ok := v.(i.F)
	return ok
}
`
	m := newModule(t, files)
	m.lint()
	m.write(edited(files, "a/a.go", "// Get", "// Frobnicate it.\nfunc (T) Frobnicate() {}\n\n// Get"))
	assert.Equal(t, []string{"example.com/m/a", "example.com/m/c"}, m.lint().analyzed)
}

// d embeds the type of a, so a new method on it can hide or change what d has.
func TestMethodWithNameThatAnImporterMentions(t *testing.T) {
	t.Parallel()
	files := chain()
	files["d/d.go"] = `// Package d embeds.
package d

import "example.com/m/a"

// Inner is embedded.
type Inner struct{}

// Frobnicate returns nothing.
func (Inner) Frobnicate() {}

type mid struct{ Inner }

// D has two embedded values.
type D struct {
	a.T
	mid
}

// Use uses the method.
func Use(d D) { d.Frobnicate() }
`
	m := newModule(t, files)
	m.lint()
	m.write(edited(files, "a/a.go", "// Get", "// Frobnicate it.\nfunc (T) Frobnicate() error { return nil }\n\n// Get"))
	r := m.lint()
	assert.Equal(t, []string{"example.com/m/a", "example.com/m/d"}, r.analyzed)
	r.requireFinding(t, "d.go", "errcheck")
}

func TestUnusedImportChangesReachImporterOfImporter(t *testing.T) {
	t.Parallel()
	files := chain()
	files["a/a.go"] += "\n// Kind is an enumeration.\ntype Kind int\n\n// Kinds.\nconst (\n\tOne Kind = iota\n\tTwo\n)\n"
	files["b/b.go"] += "\n// Of returns a kind.\nfunc Of() a.Kind { return a.One }\n"
	files["c/c.go"] = "// Package c is the top.\npackage c\n\nimport \"example.com/m/b\"\n\n// Use switches.\nfunc Use() bool {\n\tk := b.Of()\n\treturn k == 1\n}\n"
	m := newModule(t, files)
	m.lint()
	m.write(edited(files, "a/a.go", "\tTwo\n", "\tTwo\n\tThree\n"))
	assert.Equal(t, []string{"example.com/m/a", "example.com/m/b", "example.com/m/c"}, m.lint().analyzed)
}

// Two packages can declare types that print the same but differ, because an
// unexported field or method belongs to the package that declares it.
func TestUnexportedMembersBelongToTheirPackage(t *testing.T) {
	t.Parallel()
	for name, decl := range map[string]string{
		"field":            "struct{ hidden int }",
		"interface method": "interface{ hidden() }",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := func(pkg string) string {
				return "// Package " + pkg + " has a value.\npackage " + pkg + "\n\n// X is a value.\nvar X " + decl + "\n"
			}
			files := map[string]string{
				"a/a.go": source("a"),
				"b/b.go": source("b"),
				"c/c.go": `// Package c picks a value.
package c

import (
	"example.com/m/a"
	"example.com/m/b"
)

// Both keeps both imports in use.
var Both = []any{a.X, b.X}

// V is the value.
var V = a.X
`,
				"d/d.go": `// Package d needs the value of a.
package d

import (
	"example.com/m/a"
	"example.com/m/c"
)

// Set stores the value.
func Set() { a.X = c.V }
`,
			}
			m := newModule(t, files)
			require.Empty(t, m.lint().findings)
			m.write(edited(files, "c/c.go", "V = a.X", "V = b.X"))
			m.lint().requireFinding(t, "d.go", "typecheck")
		})
	}
}

// A run that fails must leave the files after the bad one alone, as a run that
// formats one file at a time does.
func TestFormatStopsAtTheFirstBadFile(t *testing.T) {
	t.Parallel()
	const untidy = "package p\n\nvar  x = 1\n"
	files := map[string]string{"p/f000.go": untidy, "p/f001.go": "not go\n"}
	for i := 2; i < 24; i++ {
		files[fmt.Sprintf("p/f%03d.go", i)] = untidy
	}
	m := newModule(t, files)
	cmd := exec.CommandContext(t.Context(), binary, "fmt", "./...")
	cmd.Dir = m.dir
	cmd.Env = append(os.Environ(), fewFilesAtOnce)
	require.Error(t, cmd.Run())

	for name, before := range files {
		after, err := os.ReadFile(filepath.Join(m.dir, name))
		require.NoError(t, err)
		if name == "p/f000.go" {
			assert.Equal(t, "package p\n\nvar x = 1\n", string(after))
			continue
		}
		assert.Equal(t, before, string(after), name)
	}
}

// ext is another module that imports this one. A type of a is part of a type
// of ext, and c and d use only ext.
func TestOtherModuleThatImportsTheMainModule(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.27\n\nrequire example.com/ext v1.0.0\n\nreplace example.com/ext => ./ext\n",
		"ext/go.mod": "module example.com/ext\n\ngo 1.27\n\nrequire example.com/m v0.0.0\n",
		"ext/ext.go": "// Package ext wraps a.\npackage ext\n\nimport \"example.com/m/a\"\n\n// E has a value of a.\ntype E struct{ V a.T }\n",
		"a/a.go":     "// Package a is the bottom.\npackage a\n\n// T is a value.\ntype T struct{ N int }\n",
		"c/c.go":     "// Package c needs a type that can be compared.\npackage c\n\nimport \"example.com/ext\"\n\n// Seen is a set.\nvar Seen = map[ext.E]bool{}\n",
		"d/d.go":     "// Package d uses a field of an embedded type.\npackage d\n\nimport \"example.com/ext\"\n\ntype wrapper struct{ ext.E }\n\n// N returns the number.\nfunc N() int { return wrapper{}.V.N }\n",
	}
	m := newModule(t, files)
	require.Empty(t, m.lint().findings)

	m.write(edited(files, "a/a.go", "N int", "N int; S []int"))
	m.lint().requireFinding(t, "c.go", "typecheck", "map key")

	m.write(edited(files, "a/a.go", "N int", "M int"))
	m.lint().requireFinding(t, "d.go", "typecheck")
}

// The first run reads other packages from source, later runs from the cache.
// What NilAway concludes must be the same, down to the positions it stores.
func TestFirstAndLaterRunsStoreTheSame(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml": nilawayConfig,
		"a/a.go": `// Package a passes a result of one function elsewhere to another.
package a

import "io"

// Read reads the start.
func Read(r io.Reader) ([]byte, error) { return io.ReadAll(io.LimitReader(r, 10)) }
`,
		"b/b.go": `// Package b makes a store what it concluded for importers.
package b

import (
	"io"

	"example.com/m/a"
)

// Read reads.
func Read(r io.Reader) ([]byte, error) { return a.Read(r) }
`,
	})
	m.runWith(m.cache)
	m.env = []string{"FASTGCL_VERIFY=1"}
	m.runWith(m.cache) // fails if a result differs
}

func TestVerifyFindsWrongCacheEntries(t *testing.T) {
	t.Parallel()
	files := chain()
	// golangci-lint does not cover the content of this file in its cache keys.
	files["header.txt"] = "Package {{ANY}}"
	files[".golangci.yml"] = `version: "2"
linters:
  default: none
  enable: [govet, goheader]
  settings:
    goheader:
      values: {regexp: {ANY: ".*"}}
      template-path: header.txt
`
	m := newModule(t, files)
	verify := func() (string, error) {
		cmd := exec.CommandContext(t.Context(), binary, "run", "--allow-parallel-runners", "./...")
		cmd.Dir = m.dir
		cmd.Env = append(os.Environ(), "GOLANGCI_LINT_CACHE="+m.cache, "FASTGCL_VERIFY=1", "GOFLAGS=", "GOWORK=off")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	before := m.runWith(m.cache)
	out, err := verify()
	require.NoError(t, err, out)
	assert.Contains(t, out, "compared cached results of 3 of 3 packages, with findings for 3")

	m.write(map[string]string{"header.txt": "Something else"})
	assert.Equal(t, before.findings, m.runWith(m.cache).findings, "the cache hides the change")
	out, err = verify()
	require.Error(t, err)
	assert.Contains(t, out, "the cache would have hidden a/a.go")
	assert.Contains(t, out, "goheader")
}

// A run whose cache writes fail in part must not leave results behind that
// make a later run miss something.
func TestFailedCacheWritesDoNotLoseFindings(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root can write to read-only directories")
	}
	for part := range 8 {
		t.Run(fmt.Sprint(part), func(t *testing.T) {
			t.Parallel()
			files := chain()
			files["a/a.go"] = strings.Replace(files["a/a.go"], "{ _, _ = format, args }", "{ fmt.Printf(format, args...) }", 1)
			files["c/c.go"] = strings.Replace(files["c/c.go"], `"text"`, "1", 1)
			m := newModule(t, files)

			// Entries are spread over 256 directories. Make every eighth of them
			// read-only for the first run.
			var locked []string
			for i := part; i < 256; i += 8 {
				dir := filepath.Join(m.cache, fmt.Sprintf("%02x", i))
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.Chmod(dir, 0o555))
				locked = append(locked, dir)
			}
			m.runWith(m.cache)
			for _, dir := range locked {
				require.NoError(t, os.Chmod(dir, 0o755))
			}

			m.lint()
			m.write(edited(files, "c/c.go", `"%d", 1`, `"%d", "text"`))
			m.lint().requireFinding(t, "c.go", "printf")
			m.write(edited(files, "a/a.go", "// Get returns", "// New is new.\nfunc New() {}\n\n// Get returns"))
			m.lint()
		})
	}
}

// The tests in _overlay and _gosec compile only inside the patched trees.
func TestOverlay(t *testing.T) {
	t.Parallel()
	if source == "" {
		t.Skip("FASTGCL_BINARY comes without its source tree")
	}
	run := func(t *testing.T, dir string, args ...string) string {
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	for name, test := range map[string]struct{ module, tests, pkg string }{
		"engine": {golangciModule, "HashFact|PluginAnalyzers|Converted", "./pkg/goanalysis"},
		"gosec":  {gosecModule, "SameCallGraph", "./internal/ssautil"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := strings.TrimSpace(run(t, source, "list", "-m", "-f", "{{.Dir}}", test.module))
			assert.NotContains(t, run(t, dir, "test", "-run", test.tests, test.pkg), "no tests to run")
		})
	}
}
