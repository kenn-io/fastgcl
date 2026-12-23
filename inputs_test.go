package main

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests that a cached run notices everything that a linter can observe, and that
// platforms and the builder leave nothing out.

func enable(linters string) string {
	return "version: \"2\"\nlinters:\n  default: none\n  enable: [" + linters + "]\n"
}

// Each edit is to an imported package. It changes a finding in the importer,
// which does not mention what changed.
func TestLintersThatLookBeyondTheImporter(t *testing.T) {
	tests := []struct {
		name, linter  string
		files         map[string]string
		file          string
		old, new      string
		before, after string // text of the finding in the importer, if any
	}{
		{
			name: "comment at a function", linter: "bodyclose",
			files: map[string]string{
				"a/a.go": "package a\n\nimport \"net/http\"\n\n// Get gets.\n//\n//bodyclose:handled\nfunc Get() (*http.Response, error) { return http.Get(\"http://localhost\") }\n",
				"b/b.go": "package b\n\nimport (\n\t\"net/http\"\n\n\t\"example.com/m/a\"\n)\n\n// C is a client.\nvar C http.Client\n\n// Use uses it.\nfunc Use() {\n\tr, err := a.Get()\n\tif err != nil {\n\t\treturn\n\t}\n\t_ = r.StatusCode\n}\n",
			},
			file: "a/a.go", old: "//bodyclose:handled", new: "// other text", after: "response body must be closed",
		},
		{
			name: "comment at a field", linter: "exhaustruct_v5",
			files: map[string]string{
				"a/a.go": "package a\n\n// T is T.\ntype T struct {\n\tAddr string\n\t//exhaustruct:optional\n\tVerify bool\n}\n",
				"b/b.go": "package b\n\nimport \"example.com/m/a\"\n\n// New makes one.\nfunc New() a.T { return a.T{Addr: \"x\"} }\n",
			},
			file: "a/a.go", old: "//exhaustruct:optional", new: "// other text", after: "missing field",
		},
		{
			name: "getter of a field", linter: "protogetter",
			files: map[string]string{
				"a/a.go": "package a\n\n// M is a message.\ntype M struct{ Name string }\n\n// ProtoReflect marks it.\nfunc (*M) ProtoReflect() {}\n\n// ProtoMessage marks it.\nfunc (*M) ProtoMessage() {}\n",
				"b/b.go": "package b\n\nimport \"example.com/m/a\"\n\n// Use uses it.\nfunc Use(m *a.M) string { return m.Name }\n",
			},
			file: "a/a.go", old: "// ProtoReflect marks it.", new: "// GetName gets.\nfunc (m *M) GetName() string { return m.Name }\n\n// ProtoReflect marks it.", after: "GetName",
		},
		{
			name: "number of methods", linter: "unused",
			files: map[string]string{
				"a/a.go": "package a\n\n// NoCopy is.\ntype NoCopy struct{}\n\n// Lock locks.\nfunc (*NoCopy) Lock() {}\n",
				"b/b.go": "package b\n\nimport \"example.com/m/a\"\n\n// S is.\ntype S struct {\n\tnc a.NoCopy\n\tN  int\n}\n",
			},
			file: "a/a.go", old: "// Lock locks.", new: "// Frobnicate it.\nfunc (*NoCopy) Frobnicate() {}\n\n// Lock locks.", after: "field nc is unused",
		},
		{
			name: "first exported method", linter: "unused",
			files: map[string]string{
				"a/a.go": "package a\n\n// T is.\ntype T struct{ _ int }\n",
				"b/b.go": "package b\n\nimport \"example.com/m/a\"\n\ntype t = a.T\n\ntype s struct{ t }\n\n// F is.\nfunc F() any { return new(s) }\n",
			},
			file: "a/a.go", old: "// T is.", new: "// Frobnicate it.\nfunc (T) Frobnicate() {}\n\n// T is.", before: "field t is unused",
		},
		{
			name: "function that an example names", linter: "govet",
			files: map[string]string{
				"a/a.go":      "package a\n\n// New is.\nfunc New() {}\n\n// Old is.\nfunc Old() {}\n",
				"a/x_test.go": "package a_test\n\nimport \"example.com/m/a\"\n\nfunc ExampleOld() {\n\ta.New()\n\t// Output:\n}\n",
			},
			file: "a/a.go", old: "\n// Old is.\nfunc Old() {}\n", new: "", after: "refers to unknown identifier: Old",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := newModule(t, map[string]string{".golangci.yml": enable(tt.linter)})
			m.write(tt.files)
			check := func(text string) {
				t.Helper()
				if r := m.lint(); text != "" {
					r.requireFinding(t, tt.linter, text)
				} else {
					assert.Empty(t, r.findings)
				}
			}
			check(tt.before)
			m.write(edited(tt.files, tt.file, tt.old, tt.new))
			check(tt.after)
		})
	}
}

// interfacecheck asks whether a type implements the interfaces of an import that
// marks one, although the package of the type mentions none of them.
func TestInterfacesOfMarkedPackages(t *testing.T) {
	const a, b = "example.com/m/a", "example.com/m/b"
	files := map[string]string{
		".golangci.yml": enable("kennlint") + "  settings:\n    custom:\n      kennlint: {type: module}\n",
		"x/x.go":        "package x\n\n// Core is embedded.\ntype Core interface{ Name() string }\n\n// Part is embedded in a parameter.\ntype Part interface{ Do(); More() }\n\n// Key is an alias.\ntype Key = string\n\n// Extra is embedded.\ntype Extra interface{ Extra() }\n",
		"a/a.go": `package a

import "example.com/m/x"

// ID is an alias.
type ID = int

// T is a value.
type T struct{ N int }

// S is unrelated.
type S struct{ N int }

// Base is the contract.
//
//kit:interfacecheck
type Base interface {
	x.Core
	Get(T) ID
}

// Other is not marked.
type Other interface{ Missing(T) }
`,
		"b/b.go": `package b

import "example.com/m/a"

// B implements a.Base.
type B struct{}

// Name names it.
func (B) Name() string { return "" }

// Get gets.
func (B) Get(a.T) int { return 0 }

// Extra is optional.
func (B) Extra() {}

// Visit visits.
func (B) Visit(interface{ Do() }) {}
`,
	}
	const optional = "// Optional is a part of it.\ntype Optional interface{ Extra() }\n\n"
	withOptional := edited(files, "a/a.go", "// Other is", optional+"// Other is")["a/a.go"]
	start := func(old, new string) string { return strings.Replace(withOptional, old, new, 1) }
	tests := []struct {
		name             string
		start            string // a/a.go before the edit
		file, old, new   string
		before, after    bool // whether B lacks an assertion
		analyzed, cached []string
	}{
		{"unrelated struct", files["a/a.go"], "a/a.go", "type S struct{ N int }", "type S struct{ N, M int }", false, false, []string{a}, []string{b}},
		{"new interface", files["a/a.go"], "a/a.go", "// Other is", optional + "// Other is", false, true, []string{a, b}, nil},
		{"method of an interface", files["a/a.go"], "a/a.go", "Missing(T)", "Extra()", false, true, []string{a, b}, nil},
		{"embedded interface of another package", withOptional, "x/x.go", "Name() string", "Name() string; More()", true, false, []string{b}, nil},
		{"target of an alias", withOptional, "a/a.go", "ID = int", "ID = string", true, false, []string{a, b}, nil},
		{"target of an alias of an alias", start("ID = int", "ID = x.Key"), "x/x.go", "Key = string", "Key = int", false, true, []string{b}, nil},
		{"method that is embedded now", withOptional, "a/a.go", "Optional interface{ Extra() }", "Optional interface{ x.Extra }", true, false, []string{a, b}, nil},
		{"embedded interface in a parameter", start("Get(T) ID", "Get(T) ID\n\tVisit(interface{ x.Part })"), "x/x.go", "Do(); More()", "Do()", false, true, []string{b}, nil},
		{"mark on another interface", withOptional, "a/a.go", "//\n//kit:interfacecheck\ntype Base", "type Base", true, false, []string{a, b}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			files := maps.Clone(files)
			files["a/a.go"] = tt.start
			m := newModule(t, files)
			check := func(missing bool) report {
				t.Helper()
				r := m.lint()
				if missing {
					r.requireFinding(t, "b/b.go", "kennlint", "interface assertion")
				} else {
					assert.Empty(t, r.findings)
				}
				return r
			}
			check(tt.before)
			change := edited(files, tt.file, tt.old, tt.new)
			if strings.HasPrefix(tt.name, "mark on") {
				change = edited(change, tt.file, "type Other", "//\n//kit:interfacecheck\ntype Other")
			}
			m.write(change)
			r := check(tt.after)
			assert.Subset(t, r.analyzed, tt.analyzed)
			for _, pkg := range tt.cached {
				assert.NotContains(t, r.analyzed, pkg)
			}
		})
	}
}

func TestRuleFilesCanAskForAnyMethod(t *testing.T) {
	t.Parallel()
	const api = "package a\n\n// T is.\ntype T struct{ N int }\n\n// Reset does nothing.\nfunc (T) Reset() {}\n"
	m := newModule(t, map[string]string{
		".golangci.yml": enable("gocritic") + "  settings:\n    gocritic:\n      disable-all: true\n      enabled-checks: [ruleguard]\n" +
			"      settings: {ruleguard: {rules: \"${config-path}/rules.go\", failOn: all}}\n",
		"rules.go": "//go:build ruleguard\n\npackage gorules\n\nimport \"github.com/quasilyte/go-ruleguard/dsl\"\n\n" +
			"func named(m dsl.Matcher) {\n\tm.Match(\"use($x)\").Report(\"use of $x\")\n}\n",
		"go.mod": "module example.com/m\n\ngo 1.27\n\nrequire github.com/quasilyte/go-ruleguard/dsl v0.3.23\n",
		"go.sum": "github.com/quasilyte/go-ruleguard/dsl v0.3.23 h1:lxjt5B6ZCiBeeNO8/oQsegE6fLeCzuMRoVWSkXC4uvY=\ngithub.com/quasilyte/go-ruleguard/dsl v0.3.23/go.mod h1:KeCP03KrjuSO0H1kTuZQCWlQPulDV6YMIXmpQss17rU=\n",
		"a/a.go": api,
		"b/b.go": "package b\n\nimport \"example.com/m/a\"\n\nfunc use(v any) { _ = v }\n\n// F is.\nfunc F() { use(a.T{}) }\n",
	})
	m.lint()
	m.write(map[string]string{"a/a.go": api + "\n// Frobnicate it.\nfunc (T) Frobnicate() {}\n"})
	assert.Contains(t, m.lint().analyzed, "example.com/m/b")
}

// The go command lists a dangling symbolic link among the ignored files.
func TestDanglingLinkInDependency(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege")
	}
	t.Parallel()
	files := map[string]string{
		".golangci.yml": enable("errcheck"),
		"go.mod":        "module example.com/m\n\ngo 1.27\n\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ./dep\n",
		"dep/go.mod":    "module example.com/dep\n\ngo 1.27\n",
		"dep/dep.go":    "package dep\n\n// Do does it.\nfunc Do() {}\n",
		"b/b.go":        "package b\n\nimport \"example.com/dep\"\n\n// Use uses it.\nfunc Use() { dep.Do() }\n",
	}
	m := newModule(t, files)
	require.NoError(t, os.Symlink("nowhere", filepath.Join(m.dir, "dep/dep_plan9.go")))
	assert.Empty(t, m.lint().findings)
	assert.Empty(t, m.lint().analyzed)
	m.write(edited(files, "dep/dep.go", "func Do() {}", "func Do() error { return nil }"))
	m.lint().requireFinding(t, "b.go", "errcheck")
}

// A file name must not read like the key of other files.
func TestFileNameWithNewline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("not a valid file name")
	}
	t.Parallel()
	const (
		ignored = "//go:build ignore\n\npackage a\n"
		finding = "package a\n\nimport \"os\"\n\n// F is.\nfunc F() { os.Remove(\"x\") }\n"
	)
	m := newModule(t, map[string]string{".golangci.yml": enable("errcheck"), "0.go": "package a\n\nimport _ \"os\"\n"})
	fake := filepath.Join(m.dir, fmt.Sprintf("a.go %x\nfile b.go", sha256.Sum256([]byte(finding))))
	require.NoError(t, os.WriteFile(fake, []byte(ignored), 0o644))
	assert.Empty(t, m.lint().findings)
	require.NoError(t, os.Remove(fake))
	m.write(map[string]string{"a.go": finding, "b.go": ignored})
	m.lint().requireFinding(t, "a.go", "errcheck")
}

// A tag can move. The new content then comes with a new checksum.
func TestRepublishedModuleVersion(t *testing.T) {
	for _, sums := range []string{"go.sum", "go.work.sum"} {
		t.Run(sums, func(t *testing.T) { testRepublishedModuleVersion(t, sums) })
	}
}

func testRepublishedModuleVersion(t *testing.T, sums string) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml": enable("errcheck"),
		"go.mod":        "module example.com/m\n\ngo 1.27\n\nrequire example.com/dep v1.0.0\n",
		"b/b.go":        "package b\n\nimport \"example.com/dep\"\n\n// Use uses it.\nfunc Use() { dep.Do() }\n",
	})
	publish := func(source string) {
		root := t.TempDir()
		dir := filepath.Join(root, "example.com/dep/@v")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		const mod = "module example.com/dep\n\ngo 1.27\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "v1.0.0.info"), []byte(`{"Version":"v1.0.0"}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "v1.0.0.mod"), []byte(mod), 0o644))
		f, err := os.Create(filepath.Join(dir, "v1.0.0.zip"))
		require.NoError(t, err)
		z := zip.NewWriter(f)
		for name, content := range map[string]string{"go.mod": mod, "dep.go": source} {
			w, err := z.Create("example.com/dep@v1.0.0/" + name)
			require.NoError(t, err)
			_, err = w.Write([]byte(content))
			require.NoError(t, err)
		}
		require.NoError(t, z.Close())
		require.NoError(t, f.Close())

		m.env = []string{
			"GOPROXY=file://" + filepath.ToSlash(root), "GONOSUMDB=*", "GONOPROXY=none", "GOPRIVATE=",
			"GOMODCACHE=" + t.TempDir(), "GOFLAGS=-modcacherw",
		}
		for _, name := range []string{"go.sum", "go.work", "go.work.sum"} {
			if err := os.Remove(filepath.Join(m.dir, name)); err != nil {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		}
		cmd := exec.CommandContext(t.Context(), "go", "mod", "tidy")
		cmd.Dir = m.dir
		cmd.Env = append(append(os.Environ(), "GOWORK=off"), m.env...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		if sums != "go.sum" {
			require.NoError(t, os.Rename(filepath.Join(m.dir, "go.sum"), filepath.Join(m.dir, sums)))
			m.write(map[string]string{"go.work": "go 1.27\n\nuse .\n"})
			m.env = append(m.env, "GOWORK=")
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("file URLs differ")
	}
	publish("package dep\n\n// Do does it.\nfunc Do() {}\n")
	assert.Empty(t, m.lint().findings)
	publish("package dep\n\n// Do does it.\nfunc Do() error { return nil }\n")
	m.lint().requireFinding(t, "b.go", "errcheck")
}

// Each type has two instances of the next one, so there are 2^40 of the last.
func TestManyGenericInstances(t *testing.T) {
	t.Parallel()
	const depth = 40
	var src strings.Builder
	src.WriteString("package a\n\n// X is.\nvar X = 1\n")
	for i := range depth {
		fmt.Fprintf(&src, "\n// T%d is.\ntype T%d[P any] struct {\n\ta *T%d[*P]\n\tb *T%d[[]P]\n}\n", i, i, i+1, i+1)
	}
	fmt.Fprintf(&src, "\n// T%d is.\ntype T%d[P any] struct{ v P }\n", depth, depth)
	m := newModule(t, map[string]string{
		".golangci.yml": enable("errcheck"),
		"a/a.go":        src.String(),
		"b/b.go":        "package b\n\nimport \"example.com/m/a\"\n\n// V is.\nvar V = a.X\n",
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "run", "--allow-parallel-runners", "./...")
	cmd.Dir = m.dir
	cmd.Env = append(os.Environ(), "GOLANGCI_LINT_CACHE="+m.cache, "GOFLAGS=", "GOWORK=off", "GOMEMLIMIT=2GiB")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// revive asks for standard library types itself, also when no other linter needs
// types.
func TestTypedRulesOfReviveAlone(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml": enable("revive") + "  settings:\n    revive:\n      rules: [{name: time-equal}]\n",
		"a/a.go":        "package a\n\nimport \"time\"\n\n// Same compares.\nfunc Same(a, b time.Time) bool { return a == b }\n",
		"b/b.go":        "package b\n\nimport \"time\"\n\n// Same compares.\nfunc Same(a, b time.Time) bool { return a == b }\n",
	})
	r := m.lint()
	r.requireFinding(t, "a.go", "time-equal")
	r.requireFinding(t, "b.go", "time-equal")
}

func (m *module) platforms(args ...string) (string, int) {
	m.t.Helper()
	cmd := exec.CommandContext(m.t.Context(), binary, append([]string{"platforms", "--goos", "linux,windows", "--"}, append(args, "./...")...)...)
	cmd.Dir = m.dir
	cmd.Env = append(append(os.Environ(), "GOLANGCI_LINT_CACHE="+m.cache, "GOFLAGS=", "GOWORK=off"), m.env...)
	out, err := cmd.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return string(out), exit.ExitCode()
	}
	require.NoError(m.t, err, string(out))
	return string(out), 0
}

func TestPlatformsLintImportersOfDifferentPackages(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml":  enable("errcheck"),
		"p/p.go":         "// Package p varies.\npackage p\n",
		"p/p_linux.go":   "package p\n\n// T is.\ntype T struct{}\n\n// Do does it.\nfunc (T) Do() {}\n",
		"p/p_windows.go": "package p\n\n// T is.\ntype T struct{}\n\n// Do does it.\nfunc (T) Do() error { return nil }\n",
		"q/q.go":         "// Package q imports p.\npackage q\n\nimport \"example.com/m/p\"\n\n// Get gets.\nfunc Get() p.T { return p.T{} }\n",
		"r/r.go":         "// Package r imports q only.\npackage r\n\nimport \"example.com/m/q\"\n\n// Use uses it.\nfunc Use() { q.Get().Do() }\n",
	})
	for range 2 {
		out, code := m.platforms()
		assert.Equal(t, 1, code, out)
		assert.Contains(t, out, "r.go:7")
		assert.NotContains(t, out, "p_linux.go")
	}
}

// q sees p only through another module, which imports the main module.
func TestPlatformsFollowImportsThroughOtherModules(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml":  enable("errcheck"),
		"go.mod":         "module example.com/m\n\ngo 1.27\n\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ./dep\n",
		"dep/go.mod":     "module example.com/dep\n\ngo 1.27\n\nrequire example.com/m v1.0.0\n",
		"dep/dep.go":     "package dep\n\nimport \"example.com/m/p\"\n\n// Get gets.\nfunc Get() p.T { return p.T{} }\n",
		"p/p.go":         "// Package p varies.\npackage p\n",
		"p/p_linux.go":   "package p\n\n// T is.\ntype T struct{}\n\n// Do does it.\nfunc (T) Do() {}\n",
		"p/p_windows.go": "package p\n\n// T is.\ntype T struct{}\n\n// Do does it.\nfunc (T) Do() error { return nil }\n",
		"q/q.go":         "// Package q imports dep only.\npackage q\n\nimport \"example.com/dep\"\n\n// Use uses it.\nfunc Use() { dep.Get().Do() }\n",
	})
	out, code := m.platforms()
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "q.go:7")
}

// A module that a local directory replaces counts like the main module.
func TestPlatformsCompareLocalReplacements(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml":      enable("errcheck"),
		"go.mod":             "module example.com/m\n\ngo 1.27\n\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ./dep\n",
		"dep/go.mod":         "module example.com/dep\n\ngo 1.27\n",
		"dep/dep.go":         "// Package dep varies.\npackage dep\n",
		"dep/dep_linux.go":   "package dep\n\n// Do does it.\nfunc Do() {}\n",
		"dep/dep_windows.go": "package dep\n\n// Do does it.\nfunc Do() error { return nil }\n",
		"q/q.go":             "// Package q imports dep.\npackage q\n\nimport \"example.com/dep\"\n\n// Use uses it.\nfunc Use() { dep.Do() }\n",
	})
	out, code := m.platforms()
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "q.go:7")
}

// Imports that the arguments do not name are compared too.
func TestPlatformsOnSomePackages(t *testing.T) {
	t.Parallel()
	files := chain()
	files[".golangci.yml"] = enable("errcheck")
	files["p/p_linux.go"] = "package p\n"
	files["p/p_windows.go"] = "package p\n"
	files["q/q.go"] = "package q\n\nimport _ \"example.com/m/p\"\n"
	m := newModule(t, files)
	for args, want := range map[string]string{
		"./b": "Linting 0 packages that differ from linux, type checking 1",
		"./q": "Linting 1 packages that differ from linux, type checking 0",
	} {
		cmd := exec.CommandContext(t.Context(), binary, "platforms", "--goos", "linux,windows", "--", "-v", args)
		cmd.Dir = m.dir
		cmd.Env = append(os.Environ(), "GOLANGCI_LINT_CACHE="+m.cache, "GOFLAGS=", "GOWORK=off")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), want, args)
	}
}

func TestPlatformsLintDirectoryNamedLikeATest(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml":          enable("errcheck"),
		"conf.test/x.go":         "// Package conf varies.\npackage conf\n",
		"conf.test/x_windows.go": "package conf\n\nimport \"os\"\n\n// F is.\nfunc F() { os.Remove(\"x\") }\n",
	})
	out, code := m.platforms()
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "conf.test/x_windows.go:6")
}

func TestPlatformsWriteReportForEachSystem(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml": enable("errcheck") + "output: {formats: {text: {path: stdout}, tab: {path: out/report.txt}}}\n",
		"a/a.go":        "package a\n\nimport \"os\"\n\n// F is.\nfunc F() { os.Remove(\"x\") }\n",
	})
	out, code := m.platforms("--output.json.path", filepath.Join(m.dir, "report.json"), "--output.html.path", os.DevNull)
	assert.Equal(t, 1, code, out)
	for name, finding := range map[string]bool{"report.linux.json": true, "report.windows.json": false, "out/report.linux.txt": true, "out/report.windows.txt": false} {
		data, err := os.ReadFile(filepath.Join(m.dir, name))
		require.NoError(t, err)
		assert.Equal(t, finding, strings.Contains(string(data), "a.go"), name)
	}
	assert.NoFileExists(t, filepath.Join(m.dir, "report.json"))
}

// Only the platforms command can ask for less than a full run.
func TestBaseSystemOfPlainRunIsIgnored(t *testing.T) {
	t.Parallel()
	m := newModule(t, map[string]string{
		".golangci.yml": enable("errcheck"),
		"a/a.go":        "package a\n\nimport \"os\"\n\n// F is.\nfunc F() { os.Remove(\"x\") }\n",
	})
	m.env = []string{"GCL_BASE_GOOS=" + runtime.GOOS}
	m.lint().requireFinding(t, "a.go", "errcheck")
}

func TestLocalCopyOfAPatchedLinterIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".custom-gcl.yml")
	config := func(module string) error {
		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, "version: %s\nplugins:\n  - module: %s\n    path: ./fork\n", golangciVersion, module), 0o644))
		_, err := readConfig(path)
		return err
	}
	require.ErrorContains(t, config(gosecModule), "has a local path")
	require.NoError(t, config(nilawayModule), "its edits are optional")
	require.NoError(t, config("example.com/linter"))
}

// golangci-lint salts its cache with the version, so everything that can change
// a finding must change it.
func TestVersionCoversPlugins(t *testing.T) {
	t.Parallel()
	plugin, elsewhere := t.TempDir(), t.TempDir()
	write := func(dir, name, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	write(plugin, "go.mod", "module example.com/lint\n\ngo 1.27\n")
	write(plugin, "lint.go", "package lint\n\nimport _ \"embed\"\n\n//go:embed words.txt\nvar Words string\n")
	write(plugin, "words.txt", "one\n")
	write(plugin, "other/other.go", "package other\n")

	// Each build has its own directory with the main module and the patched
	// ones. Its name must not matter.
	version := func(imported string) string {
		work := t.TempDir()
		b := &builder{main: filepath.Join(work, "main"), cfg: &config{}}
		write(work, "dep/go.mod", "module example.com/dep\n\ngo 1.27\n")
		write(work, "dep/dep.go", "package dep\n\nfunc Do() { panic(\"position\") }\n")
		write(b.main, "go.mod", "module example.com/main\n\ngo 1.27\n\nrequire (\n\texample.com/dep v1.0.0\n\texample.com/lint v1.0.0\n)\n\n"+
			"replace example.com/dep => "+filepath.ToSlash(filepath.Join(work, "dep"))+"\n\nreplace example.com/lint => "+filepath.ToSlash(plugin)+"\n")
		write(b.main, "cmd/golangci-lint/main.go", "package main\n\nimport (\n\t\"example.com/dep\"\n\t_ \""+imported+"\"\n)\n\nfunc main() { dep.Do() }\n")
		v, err := b.version(t.Context())
		require.NoError(t, err)
		return v
	}
	const lint = "example.com/lint"
	seen := map[string]string{}
	changes := func(what string) {
		t.Helper()
		v := version(lint)
		assert.Empty(t, seen[v], what)
		seen[v] = what
	}
	changes("the first build")
	assert.NotEmpty(t, seen[version(lint)], "the same build again")
	assert.Empty(t, seen[version(lint+"/other")], "another package of the plugin")
	write(plugin, "words.txt", "two\n")
	changes("an embedded file")

	if runtime.GOOS == "windows" {
		return // symbolic links need a privilege
	}
	write(elsewhere, "rules/rules.go", "package rules\n\nvar Strict = false\n")
	require.NoError(t, os.Symlink(filepath.Join(elsewhere, "rules"), filepath.Join(plugin, "rules")))
	write(plugin, "lint.go", "package lint\n\nimport _ \"example.com/lint/rules\"\n")
	changes("an import")
	write(elsewhere, "rules/rules.go", "package rules\n\nvar Strict = true\n")
	changes("a package behind a link")
}
