<h1 align="center">fastgcl</h1>

<p align="center">
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/kenn-io/fastgcl" alt="Go version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-GPL--3.0-yellow.svg" alt="License: GPL-3.0"></a>
  <a href="https://discord.gg/fDnmxB8Wkq"><img src="https://img.shields.io/badge/Discord-Join-5865F2?logo=discord&amp;logoColor=white" alt="Discord"></a>
</p>

<p align="center">
  <a href="#what-is-different">How it works</a> ·
  <a href="#build-a-linter">Setup Guide</a> ·
  <a href="#known-differences">Known differences</a>
</p>

**Builds custom golangci-lint binaries that lint again only what an edit affects.**

fastgcl builds a custom golangci-lint binary with a faster engine. After an
edit, it usually lints only the changed packages and the importers that the change
affects. It reads the same `.custom-gcl.yml` as `golangci-lint custom`, and the
binary has the same linters, configuration, flags and output.

<p align="center">
  <img src=".github/assets/terminal.png" width="800" alt="A terminal running custom-gcl on a sample module: results for Linux, Windows and macOS, with findings on the first two, then statistics showing one package analyzed again and five read from the cache.">
  <br>
  <sub>Linux is linted completely. The others repeat only packages whose files differ, and type check the rest.</sub>
</p>

## What you can do

- **Replace `golangci-lint custom`.** Build from the `.custom-gcl.yml` you
  already have, plugins included. See [Build a linter](#build-a-linter).
- **Lint less after an edit.** Editing a function body lints one package, not
  everything that imports it. See [What is different](#what-is-different), and
  [Known differences](#known-differences) for linters that gain less.
- **Check several operating systems at once.** `custom-gcl platforms` lints the
  first system completely, the others where their files differ, and type checks
  the rest. See [Several operating systems](#several-operating-systems).
- **See where the time goes.** Record runs with `FASTGCL_STATS`.
  `custom-gcl stats` shows how long each stage took and, given two runs, why
  packages were linted again. See
  [Finding out where the time goes](#finding-out-where-the-time-goes).
- **Verify cached results.** `FASTGCL_VERIFY=1` analyzes every package of the
  main module again and fails if a result differs. See
  [Checking the cache](#checking-the-cache).

## Build a linter

```sh
git clone https://github.com/kenn-io/fastgcl
cd fastgcl
go run . -config ../my-repo/.custom-gcl.yml -destination ../my-repo -name custom-gcl
```

It supports golangci-lint v2.15.0 only and refuses any other `version:` in
`.custom-gcl.yml`.

## What is different

golangci-lint compiles every package for its export data, and it lints a package
again when any source file below it in the import graph changes. fastgcl
replaces that part (`_overlay/pkg/goanalysis/engine*.go`):

- **Nothing is compiled.** Types come from source. Imported packages need only
  their declarations, and those are cached.
- **A change stops where its effect stops.** A package is linted again when its
  own files change, or when a declaration that it uses changes: the type, the
  value, or what a linter concluded about it. Editing a function body, or adding
  a method that an importer does not use, lints one package.
- **`fmt` formats files in parallel**, with its output in the same order.
- **Formatters remember clean files**, so an edit in a large package formats one
  file.
- **A dependency update** lints only the packages it affects, unless
  `gomodguard` or `gomoddirectives` is enabled.

It also fixes two slow spots in linters: `unused` sorted the whole package scope
once per object, and `revive` compiled the standard library to type check.

## Several operating systems

```sh
custom-gcl platforms --goos linux,windows,darwin -- ./...
```

The first system is linted completely. On the others, packages with different
files are linted and all other packages, tests included, are type checked. The
exit code is the highest of all systems. Arguments after `--` go to `run`.

Type checking finds code that does not build on a system. It does not run the
compiler's back end, so it misses the rare error that only code generation or
the assembler reports.

## Finding out where the time goes

Set `FASTGCL_STATS` to a directory, and a run writes `<GOOS>.json` there. It
holds the phases of the run and, for each package, whether it was cached and how
long each stage took. `platforms` also writes a CPU profile, `<GOOS>.pprof`, in
which samples carry the labels `stage` and `package`.

```sh
FASTGCL_STATS=/tmp/before custom-gcl platforms --goos linux,windows,darwin -- ./...
# edit something
FASTGCL_STATS=/tmp/after custom-gcl platforms --goos linux,windows,darwin -- ./...
custom-gcl stats /tmp/after/linux.json /tmp/before/linux.json
go tool pprof -tagroot stage -top custom-gcl /tmp/after/linux.pprof
```

With two runs, `stats` shows why packages were analyzed again: which part of
which import changed, its API or the facts of one analyzer, and how many
packages that alone made stale. Without the variable nothing is recorded.

## Checking the cache

A cached result is wrong if a linter observed something that the cache key does
not cover. Set `FASTGCL_VERIFY=1` to look for that. The run then analyzes every
package of the main module, also those it could have reused, and fails with a
list of differences. It takes about as long as a run without a cache. Use it for
a share of CI runs, with the cache that other runs left.

## Known differences

- Messages that name a position in *another* package can show an old line number
  until that package's API or facts change.
- A finding of NilAway that points into another package has the right line, but
  always column 1. golangci-lint reports the column in the first run and column 1
  in later ones.
- When a package does not type check, golangci-lint cancels the other packages.
  fastgcl lints them and reports both.
- NilAway, `gochecksumtype` and plugins not listed in `auditedPlugins`
  (`plugins.go`) can look at declarations that a package does not use. When one of
  them is enabled, any change to an import's API or facts lints the package
  again. `contextcheck` has nearly the same effect. Run NilAway in a separate
  configuration.
- A plugin that reads the requirements in `go.mod` must be added to
  `readsRequirements` in `engine.go`. None of the current plugins does.
- NilAway gains less. Its facts include unexported functions and positions, so
  an edit in a low-level package still lints everything above it.
- gosec's taint rules (G702, G703) report different findings from run to run,
  with golangci-lint as well. Ignore them when you compare the two.
- Memory use is higher: the garbage collector runs rarely until the heap nears
  half of the available memory. `GOGC` and `GOMEMLIMIT` override this.

## Changing it

`_overlay` holds new and replaced golangci-lint files, and `patches.go` holds
small edits to existing files. Each edit must match exactly once, so an upstream
change fails the build. To work on the engine with an editor, write out the
patched tree:

```sh
go run . -config path/to/.custom-gcl.yml -source /tmp/gcl
```

`go test .` builds the binary and checks, for many kinds of edits, that a run
with a cache reports exactly what a run without one reports. Set
`FASTGCL_BINARY` to test an existing binary.

To move to a new golangci-lint release, change `golangciVersion`, run the tests,
and compare all findings on a large repository against a stock build.

golangci-lint is licensed under the GPL-3.0, and so is this repository.
