# When a result is reused

A wrongly reused result hides a finding, and a missing finding looks like clean
code. That makes this the riskiest part of fastgcl. The code is in
[engine_uses.go](../_overlay/pkg/goanalysis/engine_uses.go) and `node.process` in
[engine.go](../_overlay/pkg/goanalysis/engine.go). For the terms used here, see
[How fastgcl works](how-it-works.md#terms).

## Three steps

For each package, the engine tries these in order:

1. **Same key.** The key covers the package's own files and settings, and the
   output of every package it imports, directly or not. If the cache has a
   result for this key, the engine uses it.
2. **Same uses.** The output of an import changed, but perhaps not in a way that
   matters here. The engine keeps up to six earlier results for the package's
   current files. Each one lists the declarations it depended on, with a hash of
   each. If all those hashes are the same now, the engine uses that result.
3. **Lint the package.** Afterwards the engine stores the result under its key,
   together with the list for step 2.

## What counts as a use

A package uses a declaration if its code refers to it, or if the type of
something in its code leads there. A type leads to its fields, and to the types
of those fields. The hash of a declaration covers its type, its value if it is a
constant, and the facts about it. The hash of a type also covers its constants and
the facts about them, because `exhaustive` asks which constants a type has.

This detailed list covers packages of the main module and of all other modules,
but not the standard library.

### Private fields

A linter can see the private fields of an imported struct. It reports a large
struct that is copied, or one with a lock. For that, the package needs a value of
the type. Often it has only a pointer, such as the `*Client` that a constructor
returns, and then a new private field changes nothing that a linter reports.

So private fields count if the package

- has a value of the type anywhere, also as a part of another value,
- converts a pointer to it to an interface or another type. `Printf` prints what a
  pointer leads to, so vet looks there too, or
- asks for the offset of one of its fields with `unsafe.Offsetof`.

They always count on systems with 32 bits, where linters look at the alignment of
fields.

A private field can hide a private method that the struct gets from an embedded
one, and then the type no longer implements an interface. So the names of such
methods always count.

### Methods

Methods are treated apart, because most new methods do not matter to most
importers. A method counts if its name

- occurs as an identifier in the package,
- is a method name of an interface that the package can see, because the method
  can decide whether a type implements that interface, or
- occurs in a string literal in the source of a linter, or
- is `Get` and an identifier in the package, because `protogetter` looks for the
  getter of a field.

The third rule exists because linters look up methods by name. As a result,
adding a method with a common name such as `Format` lints all importers that
reach the type, while `Frobnicate` lints none.

Two properties of a type count without any name, because `unused` asks for them:
whether it has exported methods, and how many methods an empty struct has.

### What counts as a whole

For these, any change to the output counts:

- packages of the standard library
- packages of other modules that a linter mentions, see below
- packages that one of these imports
- packages that declare a sum type, if `gochecksumtype` is enabled
- packages with a `bodyclose:handled` or `exhaustruct:` comment, which these
  linters read in the source of an import
- everything that an external test package with examples imports, because vet
  looks up what the name of an example refers to

For a package that declares a sum type or has such a comment, even a change to a
function body counts.

### Marked interfaces

`interfacecheck`, an analyzer of the kit plugin, asks whether a type implements
the interfaces of a package in which one is marked, also if the type's own
package mentions none of them. So the methods of all exported interfaces in such
a package count for everything above it. Its other declarations count as usual.

### What linters look up by name

A linter can look for a declaration that the package does not mention. For
example, `testifylint` checks whether testify has an `Equalf` when it sees a call
of `Equal`. The build therefore collects two lists from the string literals in the
source of the linters:

- **Import paths.** A package counts as a whole if a linter mentions its path, or a
  path above it.
- **Names** that are a string of their own, such as `"Database"`. In a direct import
  from another module, a declaration with such a name counts. This is for linters
  that recognize a package by something else than its path.

A package that is imported only indirectly counts through the declarations that
are used, or if an analyzer has facts about the package itself. So a dependency
update that brings a new indirect package lints nothing again by itself.

## Between systems

`platforms` applies the same rule to another question: has a package the same
findings on Windows as on Linux? The process for the first system writes to a file
what each package used, with the hashes. The others compare these with their own
hashes. If the files of the package and all hashes are the same, they only type check
the package.

Two things are different from step 2:

- What counts as a whole is compared only for packages of the main module and of
  local replacements, and for packages that import one. The standard library differs
  by system in what nearly every package imports, so comparing it would lint
  everything on each system.
- The decision does not depend on the cache. Otherwise a system would report a
  finding only if an earlier run had linted the package there.

If step 2 is off, or the first system could not analyze a package, the others lint
every package that imports something with other files.

## The assumption behind it

Step 2 is correct only if every analyzer looks at nothing beyond these uses. An
analyzer that lists all declarations of an import breaks the assumption.

- **Plugins** are not trusted. If one is enabled that `auditedPlugins` in
  [plugins.go](../_overlay/pkg/goanalysis/plugins.go) does not list, step 2 is
  off for the whole run. This is why NilAway belongs in a configuration of its
  own.
- **`exhaustive` with the `typeswitch` check** looks for every type that implements
  an interface, in all imports. This option turns step 2 off too.
- **Your own rules for gocritic** (`ruleguard`) can ask for anything, so rule files
  turn step 2 off too.
- **Linters that come with golangci-lint are trusted**, new ones included.
  Nothing in the build notices a new linter that looks further. Someone has to
  check, as [Moving to a new golangci-lint release](upgrading.md) describes.

## What each check can find

| Check | Compares | Misses |
| --- | --- | --- |
| `go test .` | A cached run with an empty-cache run, for small modules and chosen edits | Edits and linters that no test covers |
| `FASTGCL_VERIFY=1` | Cached results with new ones, on your code | What fastgcl gets wrong with an empty cache too |
| Comparing with golangci-lint | All findings with a stock build | What only a later, cached run gets wrong |

`FASTGCL_VERIFY` compares fastgcl with itself. It passes if the cached result and
the new result are wrong in the same way.

That happened with `gochecksumtype`. The linter reports a type switch that does
not cover all variants of a sum type. If the missing variant was a private type
of another package, golangci-lint reported it and fastgcl did not, even with an
empty cache, because the types that importers got left the variant out. Running
with `FASTGCL_VERIFY` reported no difference. Only a comparison with
golangci-lint shows a bug of this kind. It was fixed in
[#8](https://github.com/kenn-io/fastgcl/pull/8).

## Earlier mistakes

Each of these hid a finding or a type error, or could have. All have a test now.

- Two types printed the same but differed, because a private field or method
  belongs to the package that declares it.
- A module outside the main module imported it and held one of its types.
- A cache write failed, and the rest was stored as if it were complete.
- An unchecked plugin registered an analyzer from one of its dependencies, and
  the engine trusted it.
- A variant of a sum type was private to its package.
- A linter read comments of an import, or looked up a name that the importer does
  not contain. The comments were in no key at all.
- A file of a dependency could not be read. The dependency then had no output, and
  its importers did not notice later changes.
- A file name with a line break read like the key of other files.
- A module version was published again with other content.
- A constant stopped using `iota`, or a new type implemented an interface, and
  `exhaustive` was set to look at that.

When you find another one, write the test first. It should fail because a cached
run and an empty-cache run differ, or because a finding that golangci-lint
reports is missing.
