// Command fastgcl builds a custom golangci-lint binary with a faster engine.
//
// It is a replacement for "golangci-lint custom" and reads the same
// .custom-gcl.yml. The binary has the same linters, configuration, flags and
// output as the one golangci-lint builds.
package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

//go:embed all:_overlay all:_gosec
var overlay embed.FS

type config struct {
	Version     string   `yaml:"version"`
	Name        string   `yaml:"name"`
	Destination string   `yaml:"destination"`
	Plugins     []plugin `yaml:"plugins"`
}

type plugin struct {
	Module  string `yaml:"module"`
	Import  string `yaml:"import"`
	Version string `yaml:"version"`
	Path    string `yaml:"path"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "fastgcl:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	configPath := flag.String("config", ".custom-gcl.yml", "golangci-lint custom build configuration")
	destination := flag.String("destination", "", "directory for the binary (default from the configuration, or .)")
	name := flag.String("name", "", "name of the binary (default from the configuration, or custom-gcl)")
	source := flag.String("source", "", "write the patched source tree to this new directory and keep it")
	flag.Parse()
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flag.Arg(0))
	}

	cfg, err := readConfig(*configPath)
	if err != nil {
		return err
	}
	if *destination != "" {
		cfg.Destination = *destination
	}
	if *name != "" {
		cfg.Name = *name
	}

	work := *source
	if work == "" {
		if work, err = os.MkdirTemp("", "fastgcl-"); err != nil {
			return err
		}
		defer os.RemoveAll(work)
	} else if err := os.Mkdir(work, 0o755); err != nil {
		return err
	}
	if work, err = filepath.Abs(work); err != nil {
		return err
	}

	b := builder{work: work, main: filepath.Join(work, "golangci-lint"), cfg: cfg}
	return b.build(ctx)
}

func readConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &config{Name: "custom-gcl", Destination: "."}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.Version != golangciVersion {
		return nil, fmt.Errorf("%s pins golangci-lint %s, but this fastgcl supports only %s", path, cfg.Version, golangciVersion)
	}
	for i, p := range cfg.Plugins {
		if p.Module == "" || (p.Version == "") == (p.Path == "") {
			return nil, fmt.Errorf("%s: plugin %d needs a module and either a version or a path", path, i+1)
		}
		if p.Path != "" && edits[p.Module] != nil && !optional[p.Module] {
			return nil, fmt.Errorf("%s: plugin %s has a local path, but fastgcl changes that module and uses the published version", path, p.Module)
		}
		if p.Path != "" {
			if cfg.Plugins[i].Path, err = filepath.Abs(p.Path); err != nil {
				return nil, err
			}
		}
	}
	return cfg, nil
}

type builder struct {
	work string
	main string // the golangci-lint module
	cfg  *config
}

func (b *builder) build(ctx context.Context) error {
	if err := b.unpack(ctx, golangciModule, golangciVersion, b.main); err != nil {
		return err
	}
	for _, name := range removed {
		if err := os.Remove(filepath.Join(b.main, filepath.FromSlash(name))); err != nil {
			return err
		}
	}
	files, err := fs.Sub(overlay, "_overlay")
	if err != nil {
		return err
	}
	if err := copyTree(files, b.main); err != nil {
		return err
	}
	if err := b.addPlugins(ctx); err != nil {
		return err
	}

	// Patch the versions that the plugins' requirements selected.
	for i, module := range slices.Sorted(maps.Keys(edits)) {
		if module == golangciModule {
			continue
		}
		if optional[module] && !b.downloads(module) {
			continue
		}
		version, err := b.goOutput(ctx, "list", "-m", "-f", "{{.Version}}", module)
		if err != nil {
			return err
		}
		dir := filepath.Join(b.work, fmt.Sprintf("dep%d", i))
		err = b.unpack(ctx, module, version, dir)
		if optional[module] && errors.Is(err, errNoMatch) {
			fmt.Fprintf(os.Stderr, "fastgcl: %s is slower than it could be: %v\n", module, err)
			continue
		}
		if err != nil {
			return err
		}
		if _, err := b.goOutput(ctx, "mod", "edit", "-replace", module+"="+dir); err != nil {
			return err
		}
	}
	if _, err := b.goOutput(ctx, "mod", "edit", "-require", minTools); err != nil {
		return err
	}
	if _, err := b.goOutput(ctx, "mod", "tidy"); err != nil {
		return err
	}
	if err := b.writeWords(ctx); err != nil {
		return err
	}
	return b.compile(ctx)
}

// downloads reports whether the configuration names the module as a plugin with
// a version. A module can also be there because another one mentions it.
func (b *builder) downloads(module string) bool {
	for _, p := range b.cfg.Plugins {
		if p.Module == module && p.Version != "" {
			return true
		}
	}
	return false
}

// minTools is the oldest golang.org/x/tools that can store the types of a
// package correctly. Older ones forget which package an unexported interface
// method belongs to. A plugin can require a newer one.
const minTools = "golang.org/x/tools@v0.53.0"

var (
	stringLiteral = regexp.MustCompile("`[^`]*`|\"(?:[^\"\\\\\\n]|\\\\.)*\"")
	identifier    = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

// writeWords generates the lists of what the linters mention, which
// engine_uses.go embeds: words, names and import paths.
func (b *builder) writeWords(ctx context.Context) error {
	dir := filepath.Join(b.main, "pkg", "goanalysis")
	write := func(list string, found map[string]bool) error {
		text := strings.Join(slices.Sorted(maps.Keys(found)), "\n") + "\n"
		return os.WriteFile(filepath.Join(dir, "linter_"+list+".txt"), []byte(text), 0o644)
	}
	words, names, paths := map[string]bool{}, map[string]bool{}, map[string]bool{}
	lists := map[string]map[string]bool{"words": words, "names": names, "paths": paths}
	for list, found := range lists { // go list needs the embedded files to exist
		if err := write(list, found); err != nil {
			return err
		}
	}
	files, err := b.goOutput(ctx, "list", "-deps", "-f", `{{if not .Standard}}{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{end}}`, "./cmd/golangci-lint")
	if err != nil {
		return err
	}
	for file := range strings.FieldsFuncSeq(files, func(r rune) bool { return r == '\n' || r == '\r' }) {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		for _, literal := range stringLiteral.FindAll(data, -1) {
			for _, word := range identifier.FindAll(literal, -1) {
				words[string(word)] = true
			}
		}
		if filepath.Dir(filepath.FromSlash(file)) == dir {
			continue // the engine is not a linter
		}
		if err := findLookups(file, data, names, paths); err != nil {
			return err
		}
	}
	for list, found := range lists {
		if err := write(list, found); err != nil {
			return err
		}
	}
	return nil
}

var (
	wholeName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	afterDot   = regexp.MustCompile(`\.([A-Za-z_][A-Za-z0-9_]*)`)
	importPath = regexp.MustCompile(`[a-z0-9-]+(?:\.[a-z0-9-]+)+(?:/[A-Za-z0-9_~-]+(?:\.[a-z0-9]+)*)+`)
)

// findLookups finds what a linter can look up in the types of an import: names
// such as "Database" or "path.Database", and import paths. What the file itself
// imports does not count.
func findLookups(file string, data []byte, names, paths map[string]bool) error {
	syntax, err := parser.ParseFile(token.NewFileSet(), file, data, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	ast.Inspect(syntax, func(x ast.Node) bool {
		if _, ok := x.(*ast.ImportSpec); ok {
			return false
		}
		lit, ok := x.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		text, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		for _, p := range importPath.FindAllString(text, -1) {
			paths[p] = true
		}
		if wholeName.MatchString(text) {
			names[text] = true
		} else if !strings.ContainsAny(text, " \t\n") {
			for _, m := range afterDot.FindAllStringSubmatch(text, -1) {
				names[m[1]] = true
			}
		}
		return true
	})
	return nil
}

var errNoMatch = errors.New("cannot patch")

// unpack copies a module into dir and applies its edits.
func (b *builder) unpack(ctx context.Context, module, version, dir string) error {
	args := []string{"mod", "download", "-json", module + "@" + version}
	var out string
	var err error
	if module == golangciModule {
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = b.work
		out, err = output(cmd)
	} else {
		// Inside the module, go.sum verifies the download.
		out, err = b.goOutput(ctx, args...)
	}
	if err != nil {
		return err
	}
	var info struct{ Dir string }
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return fmt.Errorf("go mod download %s: %w", module, err)
	}
	if err := copyTree(os.DirFS(info.Dir), dir); err != nil {
		return err
	}
	for _, e := range edits[module] {
		path := filepath.Join(dir, filepath.FromSlash(e.file))
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if n := strings.Count(string(data), e.old); n != 1 {
			return fmt.Errorf("%w %s@%s: %s has the expected text %d times, want once", errNoMatch, module, version, e.file, n)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(data), e.old, e.new, 1)), 0o644); err != nil {
			return err
		}
	}
	if added[module] == "" {
		return nil
	}
	files, err := fs.Sub(overlay, added[module])
	if err != nil {
		return err
	}
	return copyTree(files, dir)
}

// copyTree copies files as writable; the module cache is read-only.
func copyTree(src fs.FS, dst string) error {
	return fs.WalkDir(src, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(path))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := fs.ReadFile(src, path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func (b *builder) addPlugins(ctx context.Context) error {
	var imports strings.Builder
	imports.WriteString("package main\n\nimport (\n")
	for _, p := range b.cfg.Plugins {
		path := p.Import
		if path == "" {
			path = p.Module
		}
		fmt.Fprintf(&imports, "\t_ %q\n", path)

		args := []string{"get", p.Module + "@" + p.Version}
		if p.Path != "" {
			args = []string{"mod", "edit", "-replace", p.Module + "=" + p.Path}
		}
		if _, err := b.goOutput(ctx, args...); err != nil {
			return err
		}
	}
	imports.WriteString(")\n")
	return os.WriteFile(filepath.Join(b.main, "cmd", "golangci-lint", "plugins.go"), []byte(imports.String()), 0o644)
}

func (b *builder) compile(ctx context.Context) error {
	version, err := b.version(ctx)
	if err != nil {
		return err
	}
	name := b.cfg.Name
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.MkdirAll(b.cfg.Destination, 0o755); err != nil {
		return err
	}
	target, err := filepath.Abs(filepath.Join(b.cfg.Destination, name))
	if err != nil {
		return err
	}
	// golangci-lint ignores main.version unless main.date is set too.
	_, err = b.goOutput(ctx, "build", "-trimpath", "-ldflags", "-s -w -X main.version="+version+" -X main.date=unset", "-o", target, "./cmd/golangci-lint")
	return err
}

// version names the build. golangci-lint salts its cache with the version, so it
// covers everything that can change a finding: the go command's IDs of all
// packages in the binary, which are hashes of what the compiler made of them.
func (b *builder) version(ctx context.Context) (string, error) {
	ids, err := b.goOutput(ctx, "list", "-deps", "-export", "-trimpath", "-f", "{{.ImportPath}} {{.BuildID}}", "./cmd/golangci-lint")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for line := range strings.Lines(ids) {
		// An ID also names the inputs of the package. Leave them out, because
		// those of the main package include the name of the work directory.
		pkg, id, _ := strings.Cut(strings.TrimSpace(line), " ")
		fmt.Fprintf(h, "%s %s\n", pkg, id[strings.LastIndexByte(id, '/')+1:])
	}
	return golangciVersion + "-custom-gcl-fast-" + hex.EncodeToString(h.Sum(nil))[:16], nil
}

func (b *builder) goOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = b.main
	// A cross-platform lint job still needs a linter for its own machine, and
	// a caller's workspace does not include this module.
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOOS=", "GOARCH=", "GOFLAGS=")
	return output(cmd)
}

func output(cmd *exec.Cmd) (string, error) {
	out, err := cmd.Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return "", fmt.Errorf("%s: %w\n%s", strings.Join(cmd.Args, " "), err, exit.Stderr)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.Join(cmd.Args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}
