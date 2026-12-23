# Working on fastgcl

fastgcl builds golangci-lint with its own engine, which loads packages,
schedules linters and caches results. People use the binary to gate merges.

A lost finding is the worst defect here, because nobody notices it. A cached run
must report what a run with an empty cache reports, and both must report what
golangci-lint reports, apart from the known differences in the README. When in
doubt, lint a package again.

## Read first

- [docs/how-it-works.md](docs/how-it-works.md) covers the build, the engine and
  which file does what.
- [docs/reusing-results.md](docs/reusing-results.md) covers when a cached result
  is valid. Read it before you change a cache key, a digest, facts or anything
  in `engine_uses.go`.
- [docs/upgrading.md](docs/upgrading.md) lists the steps for a new golangci-lint
  release.

## Commands

```sh
go test .                      # builds the binary, then tests it
FASTGCL_BINARY=/path/to/gcl go test .   # tests an existing binary, skips TestOverlay
go run . -config path/to/.custom-gcl.yml -source /tmp/gcl   # writes the patched tree
```

`_overlay` and `_gosec` compile only inside the patched tree, so `go build ./...`
and `go vet ./...` here do not check them.

## Rules

- Put new code in `_overlay` or `_gosec`. Use `patches.go` for small edits to
  existing files. Each edit must match exactly once.
- Copy changes you make in the patched tree back to this repository. A build
  never reads that tree again.
- For a change to the engine, add a case to `TestIncrementalRunsMatchColdRuns` or
  a test like it. `module.lint` compares each cached run with an empty-cache run.
- That comparison cannot find a mistake that both runs share. Also assert the
  finding that golangci-lint reports.
- `FASTGCL_VERIFY=1` has the same limit. It does not replace a comparison with a
  stock build.
- Do not add code to read old cache entries. Every build has its own keys.
- If you change behavior that `docs/` or the README describes, update them in the
  same change.
