# Moving to a new golangci-lint release

fastgcl supports one golangci-lint release at a time. The build stops if an edit
no longer matches or the code does not compile. It cannot tell whether the
engine's assumptions still hold for the new release, so steps 3 and 4 need a
person.

## 1. Change the version and build

Set `golangciVersion` in [patches.go](../patches.go) and the version in the
`.custom-gcl.yml` you build from. Then write out the patched tree. `-source`
needs a directory that does not exist yet.

```sh
go run . -config path/to/.custom-gcl.yml -source /tmp/gcl -destination /tmp/bin -name fastgcl
```

If an edit does not match, the error names the module, its version and the file.
Read what changed upstream before you adapt the edit. The reason for it may be
gone.

## 2. Compare the files that fastgcl replaces

Upstream changes to these files do not reach fastgcl, and the build does not
mention them. Compare them between the old and the new release:

- the files in `removed` in `patches.go`
- `pkg/goanalysis/runners.go`, which `_overlay` replaces

A fix there may be needed in the engine too.

## 3. Check new and changed linters

The engine trusts the linters that come with golangci-lint to look only at what
a package uses. [When a result is reused](reusing-results.md) explains why. A
linter that looks further loses findings without an error.

In the patched tree, list the code that goes through all declarations of a
package:

```sh
cd /tmp/gcl/golangci-lint
go list -deps -f '{{if not .Standard}}{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{end}}' ./cmd/golangci-lint |
  xargs grep -lF 'Scope().Names()'
```

For v2.15.0 this finds the engine, two helper libraries and
`go-check-sumtype`, the code behind `gochecksumtype`. For each new match, find
out whether a linter uses it on an import or only on the package it checks. The
search does not find every way to look further, so also read what new linters do
with `pass.Pkg.Imports()`, `AllObjectFacts` and `AllPackageFacts`.

- If a linter looks further only at imports it has facts about, let `outside` in
  `engine_uses.go` count these as a whole, as it does for `sumTypes`.
- If it can look at any import, make `observesMore` return true for it. This
  turns off the finer rule for every run that enables the linter.
- If it reads the requirements in `go.mod`, add it to `readsRequirements` in
  `engine.go`.

Add a test for each one.

## 4. Test and compare

```sh
go test .
```

Then compare all findings with a stock build of the same release on a large
repository. Build stock with `golangci-lint custom` if you use plugins. Set
these in the configuration so that no finding is cut off:

```yaml
issues:
  max-issues-per-linter: 0
  max-same-issues: 0
  uniq-by-line: false
```

Run both binaries with an empty cache each, then compare:

```sh
for name in stock fastgcl; do
  GOLANGCI_LINT_CACHE=$(mktemp -d) /tmp/bin/$name run --output.json.path /tmp/$name.json ./...
  jq -r '.Issues[] | "\(.Pos.Filename):\(.Pos.Line):\(.Pos.Column) \(.FromLinter): \(.Text)"' /tmp/$name.json |
    sort > /tmp/$name.txt
done
diff /tmp/stock.txt /tmp/fastgcl.txt
```

Enable as many linters as you can. gosec's taint rules, G702 and G703, vary from
run to run in both, so ignore them. The README lists the other
[known differences](../README.md#known-differences).

This covers runs with an empty cache. For cached runs, lint several commits in a
row with one cache and `FASTGCL_VERIFY=1`.
