# How fastgcl works

fastgcl is a builder. This repository holds no copy of golangci-lint and shares
no history with it. Each build downloads the golangci-lint source from the Go
module proxy, changes it, and compiles one binary.

This page covers the build, then what the new engine does differently. The rule
that decides when a result can be reused has [its own page](reusing-results.md).

## The build

`build` in [main.go](../main.go) runs these steps:

1. Download golangci-lint at `golangciVersion`, copy it to a work directory and
   apply its text edits from [patches.go](../patches.go).
2. Delete the files listed in `removed`. They load packages, schedule linters
   and cache results.
3. Copy in `_overlay`, which holds the new engine and a few new commands.
4. Add the plugins from `.custom-gcl.yml`.
5. Download and edit several linter modules in the same way, at the versions that
   Go selected after step 4. gosec also gets the files in `_gosec`.
6. Collect the identifiers and import paths that occur in the string literals of
   the source. The engine embeds these lists, and the reuse rule needs them for
   [methods](reusing-results.md#methods) and for
   [other modules](reusing-results.md#what-linters-look-up-by-name).
7. Compile. The version of the binary includes a hash of all compiled packages in
   it, so a binary with other linters never reads the cache of this one. The same
   build has the same version on every machine.

Each edit must match its file exactly once, or the build fails. NilAway is the
one exception. You choose its version in `.custom-gcl.yml`, so if the edits do
not fit, the build prints a notice and uses NilAway unchanged.

## Terms

- A **linted package** is one that you asked to lint. Its imports are loaded
  too, because the linters need their types.
- An **analyzer** is one check in the form Go's analysis library defines. A
  linter consists of one or more.
- A **fact** is what an analyzer concluded about a package or declaration and
  passes on to importers. One example is "`Logf` forwards its arguments to
  `fmt.Printf`". With it, `govet` can check calls of `Logf` in other packages.
- The **output** of a package is what importers can observe of it, meaning its
  declarations and its facts.

## What the engine does differently

### A change stops where its effect stops

golangci-lint computes the cache key of a package from its own files and the
files of everything below it in the import graph. Any edit to a package
therefore lints all its importers again, direct and indirect.

fastgcl uses the outputs of the imports in place of their files. If an output
changed, it checks whether the package uses anything that is different.

Take four packages, where `b` and `d` import `a`, and `c` imports `b`:

```text
a ──> b ──> c
└───> d
```

`d` uses only the type `a.T`. `b` also calls `a.Do`.

| Edit in `a` | golangci-lint lints | fastgcl lints |
| --- | --- | --- |
| Change the body of a private function | `a`, `b`, `c`, `d` | `a` |
| Add a method to `T` that nobody mentions | `a`, `b`, `c`, `d` | `a` |
| Make `Do` return an error | `a`, `b`, `c`, `d` | `a`, `b` |

After the last edit, both report that `b` ignores the error.

### Nothing is compiled

golangci-lint asks the go command for export data, a compiled form of each
package's types. The go command has to compile the dependencies to make it.

fastgcl reads the types from source. For a package that it only needs to import,
it skips function bodies and caches the resulting types. A linted package still
gets a full type check.

### Importers wait for less

In golangci-lint, a package starts when every linter has finished with all its
imports. In fastgcl, it starts when the analyzers that produce facts have
finished, because importers use nothing else. The other analyzers go on in the
background.

### Facts stay where they are

golangci-lint copies the facts of all dependencies into each importer. fastgcl
keeps them with the package they describe, and importers look them up there. It
decodes cached facts only when an analyzer asks for them.

### `go.mod` is not part of every key

golangci-lint adds the whole `go.mod` to every cache key, so updating one
dependency lints everything again. fastgcl leaves out the requirements, unless
`gomodguard` or `gomoddirectives` is enabled, because these two read them. An
updated dependency still counts through its packages. Other settings, such as
the Go version, stay in the key.

### Memory for time

The garbage collector runs rarely until the heap nears half of the available
memory. `GOGC` and `GOMEMLIMIT` override this.

## Changes to single linters

The changes above run linters less often. The edits below make a linter cheaper
each time it runs.

| Linter | Change |
| --- | --- |
| `gosec` | Asks once whether a type implements an interface, where it asked again for each method. Parses a keyboard layout once. |
| `nilaway` | Merges the facts of imports faster, and stores its `nolint` ranges in a fixed order. |
| `forbidigo` | Computes positions for debug output only if that output is on. |
| `wastedassign` | Stops copying the instruction list for each instruction. |
| `staticcheck` | `S1038` first looks for a call of `Sprintf`. |
| `unused` | Sorts the names of a package once. |
| `errorlint` | Checks for `fmt.Errorf` before it formats a type. |
| `revive` | Uses the types that the engine has loaded. |
| `gocritic` | Loads its rules while the go command lists packages. |

Two steps after linting also do less. The `nolint` filter parses only files that
contain "nolint", and the line directive step only files that have such a
directive.

## Where to look

| File | Content |
| --- | --- |
| `main.go` | The builder |
| `patches.go` | The supported version, the removed files and all edits |
| `_overlay/pkg/goanalysis/engine.go` | The import graph, cache keys and the steps for one package |
| `_overlay/pkg/goanalysis/engine_analyze.go` | Loads types and runs analyzers |
| `_overlay/pkg/goanalysis/engine_facts.go` | Stores facts and computes outputs |
| `_overlay/pkg/goanalysis/engine_uses.go` | Decides what can be reused |
| `_overlay/pkg/goanalysis/engine_reach.go` | Finds the types that a package uses, and whether their private fields count |
| `_overlay/pkg/goanalysis/engine_platform.go` | Compares what a package uses between systems, for `platforms` |
| `_overlay/pkg/goanalysis/engine_verify.go` | `FASTGCL_VERIFY` |
| `_gosec` | The call graph for gosec |
| `main_test.go` | Compares cached runs with runs that have an empty cache |

In `engine.go`, start at `node.process`. It handles one package from its cache
key to its findings.
