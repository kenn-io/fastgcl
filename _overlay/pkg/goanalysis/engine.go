package goanalysis

import (
	"crypto/rand"
	"encoding/gob"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"math/bits"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/golangci/golangci-lint/v2/internal/cache"
	"github.com/golangci/golangci-lint/v2/internal/errorutil"
	"github.com/golangci/golangci-lint/v2/pkg/goanalysis/pkgerrors"
	"github.com/golangci/golangci-lint/v2/pkg/logutils"
	"github.com/golangci/golangci-lint/v2/pkg/result"
	"github.com/golangci/golangci-lint/v2/pkg/timeutils"
)

var debugf = logutils.Debug(logutils.DebugKeyGoAnalysis)

// Diagnostic is a finding of one analyzer, with its resolved position.
type Diagnostic struct {
	analysis.Diagnostic
	Analyzer *analysis.Analyzer
	Position token.Position
	Pkg      *packages.Package
	File     *token.File
}

// engine analyzes packages bottom-up over the import graph.
//
// Every package has a key: its own files plus the outputs of every package it
// transitively imports. The output of a package is only what an importer can
// observe, which is its API (types reachable from exported objects, without
// positions) and its analysis facts. An edit that leaves the output unchanged,
// such as one to a function body, therefore stops at the edited package.
//
// Nothing is compiled. Types of a package that needs no analysis come from the
// cache, or from its declarations when the cache has none, and only when an
// importer needs them.
type engine struct {
	log      logutils.Log
	cache    *cache.Cache
	loadMode LoadMode
	sw       *timeutils.Stopwatch

	analyzers     []*analysis.Analyzer // run on the initial packages
	factAnalyzers []*analysis.Analyzer // also run on every dependency

	nodes   []*node  // sorted by package ID
	local   bitset   // nodes for which IsLocal is true
	byTypes sync.Map // *types.Package -> *node
	byPkg   map[*packages.Package]*node

	records bool // results can be reused by what they depend on, see engine_uses.go

	moduleSums map[string]string // from go.sum, by path and version

	cpu     chan struct{} // bounds running analyzers, parsers and type checkers
	pkgSlot chan struct{} // bounds packages held in memory

	passMu    sync.Mutex
	passToPkg map[*analysis.Pass]*packages.Package

	verifyMu   sync.Mutex
	mismatches []string // see EnvVerify

	statsMu      sync.Mutex
	analyzerTime map[string]float64
}

// node is one package of the import graph.
type node struct {
	e         *engine
	pkg       *packages.Package
	index     int
	direct    []*node
	closure   bitset // transitive imports
	initial   bool   // linted
	checkOnly bool   // type checked with function bodies, not linted
	compared  bool   // checkOnly if the findings are the same as on the base system
	told      bool   // see tellObserved
	needFacts bool   // a linted package may import it
	tracked   bool   // see isTracked

	// The go command lists a package again for each test binary in which the
	// package or something below it includes test files.
	plain    *node // the package without test files, for such a variant
	sameSrc  bool  // the variant has the files of plain
	imported bool  // some package imports this one

	sent     map[*analysis.Analyzer][]encodedFact // facts as importers will see them
	digested chan struct{}                        // closed once the fields up to summary are final
	files    cache.Digest                         // files and settings of the package
	own      cache.Digest                         // files, the system, and what it ignores
	key      cache.Digest                         // own and the outputs of all imports
	output   cache.Digest
	summary  summary

	incomplete    bool // the summary could not be computed, or the package has an error
	interfaceOnce sync.Once
	interfaces    map[string]bool

	identifiers    []string // of an analyzed package, like the fields below
	interfaceNames []string
	directives     bool // see summary.Directives
	usesKnown      bool
	uses           []use
	usesOutside    cache.Digest

	// Importers see the types and facts of a package as they come from the
	// cache, also in the run that analyzes it. Cached types have less exact
	// positions, and linters that compare positions would otherwise conclude
	// something else in the first run than in later ones.
	exported  *types.Package
	typesBlob []byte    // the cached form, until it is read
	loadTypes sync.Once // sets exported
	typesErr  error
	analyzed  bool        // pkg.Types comes from a full type check of the source
	loaded    atomic.Bool // exported is set

	facts map[*analysis.Analyzer]*factSet

	fromCache bool // issues come from the cache
	issues    []*result.Issue

	cachedIssues []EncodingIssue // the source of issues
	actions      map[*analysis.Analyzer]*action
	err          error

	expected expected
	stats    nodeStats
}

type bitset []uint64

func (b bitset) add(i int)      { b[i/64] |= 1 << (i % 64) }
func (b bitset) has(i int) bool { return b[i/64]&(1<<(i%64)) != 0 }
func (b bitset) union(o bitset) {
	for i := range o {
		b[i] |= o[i]
	}
}

func (b bitset) overlaps(o bitset) bool {
	for i := range o {
		if b[i]&o[i] != 0 {
			return true
		}
	}
	return false
}

func (b bitset) each(f func(int)) {
	for i, w := range b {
		for ; w != 0; w &= w - 1 {
			f(i*64 + bits.TrailingZeros64(w))
		}
	}
}

// summary is the cached outcome of a package for its importers.
type summary struct {
	Output cache.Digest            // covers Parts
	Parts  map[string]cache.Digest // the API and the facts of each analyzer
	Facts  map[string][]byte       // by analyzer name

	// Base is the output without the declarations that test files add. It
	// equals the Base of the plain package if test files change nothing that
	// importers of the plain package can observe.
	Base  cache.Digest
	Names []string // package-level names, when Base covers all of them

	// These are only for tracked packages.
	Decls        *declarations
	Package      cache.Digest // see declarations.Package
	PackageFacts bool         // whether Package covers a fact
	Lookups      cache.Digest // see declarations.lookups
	Contracts    cache.Digest // see node.contracts

	Interfaces []string // method names of the package's interfaces

	// Directives is set if linters of importers read comments of the package.
	// Its output then covers its source.
	Directives bool
}

func newEngine(log logutils.Log, pkgCache *cache.Cache, loadMode LoadMode, sw *timeutils.Stopwatch,
	analyzers []*analysis.Analyzer,
) *engine {
	procs := runtime.GOMAXPROCS(-1)
	e := &engine{
		log:       log,
		cache:     pkgCache,
		loadMode:  loadMode,
		sw:        sw,
		analyzers: analyzers,
		cpu:       make(chan struct{}, procs),
		pkgSlot:   make(chan struct{}, procs),
		passToPkg: map[*analysis.Pass]*packages.Package{},

		analyzerTime: map[string]float64{},
	}

	seen := map[*analysis.Analyzer]bool{}
	var visit func(a *analysis.Analyzer)
	visit = func(a *analysis.Analyzer) {
		if seen[a] {
			return
		}
		seen[a] = true
		for _, req := range a.Requires {
			visit(req)
		}
		if len(a.FactTypes) > 0 {
			e.factAnalyzers = append(e.factAnalyzers, a)
		}
	}
	for _, a := range analyzers {
		visit(a)
	}
	slices.SortStableFunc(e.factAnalyzers, func(a, b *analysis.Analyzer) int { return strings.Compare(a.Name, b.Name) })

	for _, a := range e.factAnalyzers {
		for _, f := range a.FactTypes {
			gob.Register(f)
		}
	}
	e.records = e.canUseRecords()
	return e
}

func (e *engine) run(pkgs []*packages.Package) {
	done := TrackSpan("build graph")
	e.buildGraph(pkgs, checkOnly)
	if e.records && observedIn() != nil {
		for _, pkg := range compared {
			e.byPkg[pkg].compared = true
		}
	}
	done()
	checkOnly, compared = nil, nil
	e.announce()

	defer TrackSpan("analyze")()
	var wg sync.WaitGroup
	for _, n := range e.nodes {
		wg.Go(n.process)
	}
	wg.Wait()
}

func (e *engine) buildGraph(pkgs, check []*packages.Package) {
	byPkg := map[*packages.Package]*node{}
	e.byPkg = byPkg
	var order []*node // dependencies first
	var visit func(pkg *packages.Package) *node
	visit = func(pkg *packages.Package) *node {
		if n := byPkg[pkg]; n != nil {
			return n
		}
		n := &node{e: e, pkg: pkg, digested: make(chan struct{})}
		n.tracked = n.isTracked()
		byPkg[pkg] = n
		if e.loadMode >= LoadModeTypesInfo {
			for _, path := range slices.Sorted(maps.Keys(pkg.Imports)) {
				if imp := pkg.Imports[path]; imp.PkgPath != unsafePkgName {
					n.direct = append(n.direct, visit(imp))
				}
			}
		}
		order = append(order, n)
		return n
	}
	for _, pkg := range pkgs {
		visit(pkg).initial = true
	}
	for _, n := range order {
		n.needFacts = true
	}
	for _, pkg := range check {
		if n := visit(pkg); !n.initial {
			n.checkOnly = true
		}
	}

	plain := map[string]*node{}
	for _, n := range order {
		for _, d := range n.direct {
			d.imported = true
		}
		if n.pkg.ID == n.pkg.PkgPath {
			plain[n.pkg.PkgPath] = n
		}
	}
	for _, n := range order {
		if p := plain[n.pkg.PkgPath]; p != nil && p != n {
			n.plain = p
			n.sameSrc = slices.Equal(n.pkg.CompiledGoFiles, p.pkg.CompiledGoFiles)
		}
	}

	// Without types nothing is loaded that StdImporter could find.
	var std map[string]*node
	if e.loadMode >= LoadModeTypesInfo {
		std = map[string]*node{}
	}
	for _, n := range order {
		if std != nil && n.pkg.Module == nil && n.pkg.ID == n.pkg.PkgPath {
			std[n.pkg.PkgPath] = n
		}
	}
	stdPackages.Store(&std)
	e.moduleSums = readModuleSums(order)

	e.nodes = slices.SortedFunc(slices.Values(order), func(a, b *node) int { return strings.Compare(a.pkg.ID, b.pkg.ID) })
	e.local = make(bitset, (len(e.nodes)+63)/64)
	for i, n := range e.nodes {
		n.index = i
		if IsLocal(n.pkg) {
			e.local.add(i)
		}
	}
	for _, n := range order {
		n.closure = make(bitset, (len(e.nodes)+63)/64)
		for _, d := range n.direct {
			n.closure.add(d.index)
			n.closure.union(d.closure)
		}
	}
}

// node returns the node that owns pkg, or nil.
func (e *engine) node(pkg *types.Package) *node {
	n, _ := e.byTypes.Load(pkg)
	nd, _ := n.(*node)
	return nd
}

func (n *node) process() {
	waiting := time.Now()
	for _, d := range n.direct {
		<-d.digested
	}
	if n.plain != nil && n.sameSrc {
		<-n.plain.digested
	}
	n.trackWait("imports", waiting)
	published := false
	publish := func() {
		if !published {
			published = true
			if n.err != nil {
				// Nobody knows what importers would observe, so they must not
				// store or reuse anything.
				n.incomplete = true
				n.output = uniqueDigest()
			}
			n.stats.ready = time.Now()
			close(n.digested)
		}
	}
	defer n.tellObserved() // importers do not wait for it
	defer publish()
	defer func() {
		if p := recover(); p != nil {
			n.err = errorutil.NewPanicError(fmt.Sprintf("package %q: %v", n.pkg.PkgPath, p), stack())
		}
	}()

	reused := false
	n.track("compute key", func() {
		if reused = n.reusePlain(); reused && n.verifies() {
			n.expectSummary(n.summary)
			reused, n.summary = false, summary{}
		}
		if !reused {
			n.err = n.computeKey()
		}
	})
	if reused {
		n.stats.action = "variant"
	}
	if reused || n.err != nil {
		return
	}
	if n.compared {
		n.compareWithBase()
	}

	// Findings and outputs are cached apart: another lint configuration run
	// may have stored one without the other.
	var sum summary
	var haveSummary bool
	checked := !n.checkOnly
	n.track("read cache", func() {
		var err error
		haveSummary, err = n.e.cache.GetGob(n.subkey(n.summaryKind()), &sum)
		if err != nil {
			n.e.log.Warnf("Failed to read summary of %s: %s", n.pkg.PkgPath, err)
		}
		if n.initial {
			n.fromCache = n.loadIssues()
		}
		if n.checkOnly {
			_, err := n.e.cache.GetBlob(n.subkey("checked"))
			checked = err == nil
		}
		if !haveSummary {
			if r := n.findRecord(n.summaryKind()); r != nil && r.Summary != nil {
				sum, haveSummary = *r.Summary, true
				_ = n.e.cache.PutGob(n.subkey(n.summaryKind()), sum) // a miss only costs time
			}
		}
		if n.initial && !n.fromCache {
			if r := n.findRecord("issues"); r != nil {
				n.setCachedIssues(r.Issues)
				n.fromCache = true
				_ = n.e.cache.PutGob(n.subkey("issues"), r.Issues)
			}
		}
		if !checked && n.findRecord("checked") != nil {
			checked = true
			_ = n.e.cache.PutBlob(n.subkey("checked"), nil)
		}
	})
	if n.verifies() {
		if haveSummary {
			n.expectSummary(sum)
		}
		if n.fromCache {
			n.expectIssues(n.cachedIssues)
			n.issues, n.cachedIssues = nil, nil
		}
		haveSummary, n.fromCache, checked = false, false, !n.checkOnly
	}
	if haveSummary {
		n.summary = sum
		n.output = sum.Output
		if checked && (!n.initial || n.fromCache) {
			n.setCachedFacts(sum.Facts)
			n.stats.action = "cached"
			return
		}
	}

	debugf("analyze %s key %x: summary cached %t, issues cached %t", n.pkg.ID, n.key[:6], haveSummary, n.fromCache)

	n.stats.action = "analyzed"
	waiting = time.Now()
	n.e.pkgSlot <- struct{}{}
	defer func() { <-n.e.pkgSlot }()
	n.trackWait("package slot", waiting)
	n.stats.start = time.Now()
	defer func() { n.stats.end = time.Now() }()

	n.analyze(func() {
		if n.err == nil && !haveSummary {
			n.saveSummary()
			debugf("output %s key %x: %x", n.pkg.ID, n.key[:6], n.output[:6])
		}
		n.verifyOutput()
		if n.err == nil && n.imported && !n.incomplete {
			if haveSummary {
				n.setCachedFacts(n.summary.Facts)
			} else {
				n.setSentFacts()
			}
		}
		if n.err == nil && n.checkOnly {
			_ = n.e.cache.PutBlob(n.subkey("checked"), nil) // a miss only costs time
		}
		publish()
		if n.err != nil {
			return
		}
		n.onCPU(func() { n.track("find uses", n.rememberUses) })
		n.tellObserved()
		if !n.incomplete {
			n.saveRecord(n.summaryKind(), record{Summary: &n.summary})
		}
		if n.checkOnly {
			n.saveRecord("checked", record{})
		}
	})
}

// summaryKind keeps the summaries of packages without importers apart, since
// they have no output.
func (n *node) summaryKind() string {
	if n.imported {
		return "summary"
	}
	return "leaf"
}

// reusePlain takes over the results of the plain package if this variant has
// the same files and sees the same imports.
func (n *node) reusePlain() bool {
	p := n.plain
	if p == nil || !n.sameSrc || n.initial || n.checkOnly || p.err != nil || p.incomplete || !p.imported || n.needFacts != p.needFacts {
		return false
	}
	seen := map[string]*node{}
	n.closure.each(func(i int) {
		d := n.e.nodes[i]
		seen[d.pkg.PkgPath] = d
	})
	same := true
	p.closure.each(func(i int) {
		d := n.e.nodes[i]
		v := seen[d.pkg.PkgPath]
		same = same && v != nil && (v == d || v.err == nil && v.summary.Base == d.summary.Base && v.summary.Base != cache.Digest{})
	})
	if !same {
		return false
	}
	n.key, n.output, n.summary = p.key, p.output, p.summary
	n.setCachedFacts(p.summary.Facts)
	return true
}

// computeKey hashes everything the results of the package depend on: its own
// files and settings, and the outputs of its transitive imports.
func (n *node) computeKey() error {
	h, err := cache.NewDigest("package files")
	if err != nil {
		return err
	}
	pkg := n.pkg
	fmt.Fprintf(h, "id %s\n", pkg.ID)
	if m := pkg.Module; m != nil {
		fmt.Fprintf(h, "module %s %s go%s\n", m.Path, m.Version, m.GoVersion)
	}
	for _, path := range slices.Sorted(maps.Keys(pkg.Imports)) {
		fmt.Fprintf(h, "import %s %s\n", path, pkg.Imports[path].ID)
	}
	if err := n.hashFiles(h, "compiled", pkg.CompiledGoFiles); err != nil {
		return err
	}
	if err := n.hashFiles(h, "other", pkg.OtherFiles); err != nil {
		return err
	}
	n.files = h.Sum()

	if h, err = cache.NewDigest("package and system"); err != nil {
		return err
	}
	fmt.Fprintf(h, "files %x\nplatform %s\n", n.files, platform())
	if err := n.hashFiles(h, "ignored", pkg.IgnoredFiles); err != nil {
		return err
	}
	n.own = h.Sum()
	n.stats.own = n.own

	if h, err = cache.NewDigest("package"); err != nil {
		return err
	}
	fmt.Fprintf(h, "own %x\n", n.own)
	n.closure.each(func(i int) {
		d := n.e.nodes[i]
		fmt.Fprintf(h, "dep %s %x\n", d.pkg.ID, d.output)
	})
	n.key = h.Sum()
	return nil
}

// hashFiles writes the names and the content of files to h.
func (n *node) hashFiles(h io.Writer, kind string, files []string) error {
	for _, f := range files {
		// File names are quoted, because they can contain anything.
		if id, sum, ok := n.e.immutableFile(n.pkg.Module, f); ok {
			fmt.Fprintf(h, "%s %q %s\n", kind, id, sum)
			continue
		}
		name := filepath.Base(f)
		if m := n.pkg.Module; m != nil && m.Dir != "" {
			if rel, err := filepath.Rel(m.Dir, f); err == nil && filepath.IsLocal(rel) {
				name = filepath.ToSlash(rel)
			}
		}
		sum, err := n.e.cache.FileDigest(f)
		if errors.Is(err, fs.ErrNotExist) && kind != "compiled" {
			// A dangling symbolic link. The go command lists it.
			fmt.Fprintf(h, "%s %q missing\n", kind, name)
			continue
		}
		if err != nil {
			return fmt.Errorf("hash %s: %w", f, err)
		}
		fmt.Fprintf(h, "%s %q %x\n", kind, name, sum)
	}
	return nil
}

// readModuleSums returns the checksums in the go.sum files of the main modules.
func readModuleSums(nodes []*node) map[string]string {
	sums := map[string]string{}
	seen := map[string]bool{}
	for _, n := range nodes {
		if !n.inMainModule() || seen[n.pkg.Module.GoMod] {
			continue
		}
		seen[n.pkg.Module.GoMod] = true
		data, err := os.ReadFile(strings.TrimSuffix(n.pkg.Module.GoMod, ".mod") + ".sum")
		if err != nil {
			continue // a module without dependencies has none
		}
		for line := range strings.Lines(string(data)) {
			if f := strings.Fields(line); len(f) == 3 && !strings.HasSuffix(f[1], "/go.mod") {
				sums[f[0]+" "+f[1]] = f[2]
			}
		}
	}
	return sums
}

func uniqueDigest() cache.Digest {
	var b [32]byte
	_, _ = rand.Read(b[:]) // never fails
	return digestOf("unique", b[:])
}

// immutableFile identifies a file of a downloaded module by module version and
// checksum. The go command verifies those files and never changes them. Without a
// checksum in go.sum, as in some workspaces, the content of the file has to count:
// a version can be published again.
func (e *engine) immutableFile(m *packages.Module, file string) (id, sum string, ok bool) {
	if m == nil || m.Main || m.Replace != nil || m.Version == "" || m.Dir == "" ||
		!strings.HasSuffix(filepath.ToSlash(m.Dir), "@"+m.Version) {
		return "", "", false
	}
	if sum = e.moduleSums[m.Path+" "+m.Version]; sum == "" {
		return "", "", false
	}
	rel, err := filepath.Rel(m.Dir, file)
	if err != nil || !filepath.IsLocal(rel) {
		return "", "", false
	}
	return m.Path + "@" + m.Version + "/" + filepath.ToSlash(rel), sum, true
}

// readsRequirements reports whether a checks the dependencies listed in go.mod.
// Other analyzers see a dependency only through its packages.
func readsRequirements(a *analysis.Analyzer) bool {
	return strings.HasPrefix(a.Name, "gomodguard") || strings.HasPrefix(a.Name, "gomoddirectives")
}

// factAnalyzers returns the analyzers to run for the sake of importers.
func (n *node) factAnalyzers() []*analysis.Analyzer {
	if !n.needFacts {
		return nil
	}
	return n.e.factAnalyzers
}

func (n *node) subkey(kind string) cache.Digest { return n.subkeyOf(n.key, kind) }

func (n *node) subkeyOf(key cache.Digest, kind string) cache.Digest {
	h, err := cache.NewDigest(kind)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(h, "%x\n", key)
	analyzers := n.factAnalyzers()
	if strings.HasSuffix(kind, "issues") {
		analyzers = n.e.analyzers
		fmt.Fprintf(h, "go.mod %s\n", cache.GoModDigest(slices.ContainsFunc(analyzers, readsRequirements)))
	}
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for _, a := range analyzers {
			if !yield(a.Name) {
				return
			}
		}
	}) {
		fmt.Fprintf(h, "analyzer %s\n", name)
	}
	return h.Sum()
}

// extractDiagnostics returns the findings of the analyzed packages in a stable
// order, and one error for each package that could not be analyzed.
func (e *engine) extractDiagnostics(pkgs []*packages.Package) (diags []*Diagnostic, errs []error) {
	byPkg := map[*packages.Package]*node{}
	for _, n := range e.nodes {
		byPkg[n.pkg] = n
		if n.err == nil {
			continue
		}
		if pe, ok := n.err.(*errorutil.PanicError); ok {
			panic(pe)
		}
		if n.initial || n.checkOnly {
			errs = append(errs, n.err)
		}
	}

	// A file can belong to several packages, such as foo and foo.test.
	type key struct {
		token.Position
		*analysis.Analyzer
		message string
	}
	seen := map[key]bool{}
	for _, a := range e.analyzers {
		for _, pkg := range pkgs {
			act := byPkg[pkg].actions[a]
			if act == nil || !byPkg[pkg].initial {
				continue
			}
			for _, d := range act.diagnostics {
				pos := GetFilePositionFor(pkg.Fset, d.Pos)
				k := key{pos, a, d.Message}
				if seen[k] {
					continue
				}
				seen[k] = true
				diags = append(diags, &Diagnostic{
					Diagnostic: d,
					Analyzer:   a,
					Position:   pos,
					Pkg:        pkg,
					File:       pkg.Fset.File(d.Pos),
				})
			}
		}
	}
	return diags, errs
}

func illTyped(pkg *packages.Package) error {
	return fmt.Errorf("analysis skipped: %w", &pkgerrors.IllTypedError{Pkg: pkg})
}

func factType(fact analysis.Fact) reflect.Type {
	t := reflect.TypeOf(fact)
	if t.Kind() != reflect.Pointer {
		panic(fmt.Sprintf("invalid Fact type: got %T, want pointer", fact))
	}
	return t
}
