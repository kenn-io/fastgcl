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
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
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

	patched []string // versions of the modules that got edits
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
		b.patched = append(b.patched, module+"@"+version)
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

// writeWords generates the word list that engine_uses.go embeds.
func (b *builder) writeWords(ctx context.Context) error {
	dir := filepath.Join(b.main, "pkg", "goanalysis")
	// go list needs the embedded file to exist.
	words := filepath.Join(dir, "linter_words.txt")
	if err := os.WriteFile(words, nil, 0o644); err != nil {
		return err
	}
	files, err := b.goOutput(ctx, "list", "-deps", "-f", `{{if not .Standard}}{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{end}}`, "./cmd/golangci-lint")
	if err != nil {
		return err
	}
	found := map[string]bool{}
	for file := range strings.FieldsFuncSeq(files, func(r rune) bool { return r == '\n' || r == '\r' }) {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		for _, literal := range stringLiteral.FindAll(data, -1) {
			for _, word := range identifier.FindAll(literal, -1) {
				found[string(word)] = true
			}
		}
	}
	return os.WriteFile(words, []byte(strings.Join(slices.Sorted(maps.Keys(found)), "\n")+"\n"), 0o644)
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
	version, err := b.version()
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

// version names the build. golangci-lint salts its cache with the version, so
// it covers everything that can change a finding.
func (b *builder) version() (string, error) {
	h := sha256.New()
	err := fs.WalkDir(overlay, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return hashFile(h, overlay, path, path)
	})
	if err != nil {
		return "", err
	}
	for _, module := range slices.Sorted(maps.Keys(edits)) {
		fmt.Fprintf(h, "%s %q\n", module, edits[module])
	}
	for _, p := range b.cfg.Plugins {
		fmt.Fprintf(h, "plugin %q %q\n", p.Module+"@"+p.Version, p.Import)
		if p.Path == "" {
			continue
		}
		err := fs.WalkDir(os.DirFS(p.Path), ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == ".git" {
				return fs.SkipDir
			}
			// All files count, since code can embed any of them. A link counts as
			// the file it leads to.
			if info, err := fs.Stat(os.DirFS(p.Path), path); err != nil || !info.Mode().IsRegular() {
				return nil
			}
			return hashFile(h, os.DirFS(p.Path), path, p.Module+"/"+path)
		})
		if err != nil {
			return "", err
		}
	}
	for _, module := range b.patched {
		fmt.Fprintf(h, "patched %s\n", module)
	}
	// go.sum covers the other dependency versions that the plugins selected.
	if err := hashFile(h, os.DirFS(b.main), "go.sum", "go.sum"); err != nil {
		return "", err
	}
	return golangciVersion + "-custom-gcl-fast-" + hex.EncodeToString(h.Sum(nil))[:16], nil
}

func hashFile(w io.Writer, fsys fs.FS, path, name string) error {
	data, err := fs.ReadFile(fsys, path)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%s %d\n", name, len(data))
	_, err = w.Write(data)
	return err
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
