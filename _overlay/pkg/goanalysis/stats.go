package goanalysis

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"strings"
	"sync"
	"time"

	"github.com/golangci/golangci-lint/v2/internal/cache"
)

// EnvStats names a directory. When it is set, a run writes what it did, and how
// long each part took, to <GOOS>.json there.
const EnvStats = "FASTGCL_STATS"

var (
	statsDir     = os.Getenv(EnvStats)
	processStart = time.Now()

	runStatsMu sync.Mutex
	runStats   RunStats
)

// RunStats describes one run. All times are in seconds.
type RunStats struct {
	GOOS    string
	Procs   int
	Seconds float64
	CPU     map[string]float64 // estimate of the Go runtime, without the go command
	Spans   []Span
	Engines []EngineStats
}

// Span is a phase of the run. Start counts from the start of the process.
type Span struct {
	Name           string
	Start, Seconds float64
}

// EngineStats describes one pass over the import graph.
type EngineStats struct {
	Analyzers map[string]float64
	Packages  []PackageStats
}

// PackageStats describes one package of the import graph.
//
// Own and Parts identify the inputs of its importers' cache keys, so two runs
// can be compared to find out why a package was not cached.
type PackageStats struct {
	ID      string
	Role    string // lint, check or import
	Action  string // cached, variant, analyzed or failed
	Imports []int  // direct, as indexes into EngineStats.Packages
	Own     string // digest of the package's files and settings, empty for a variant
	Parts   map[string]string

	// Work and Waits hold elapsed time by stage. Work includes time in which
	// the scheduler ran something else, so use a CPU profile for exact shares.
	Work  map[string]float64
	Waits map[string]float64

	// Differs says why the platforms command lints the package on this system
	// too, although its own files are the same as on the base system.
	Differs string

	// Start is when the analysis began, Ready when importers could proceed.
	Start, Ready, End float64
}

type nodeStats struct {
	mu                sync.Mutex
	action            string
	own               cache.Digest
	work, waits       map[string]time.Duration
	start, ready, end time.Time
	differs           string // see node.differsFrom
}

func sinceStart(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return t.Sub(processStart).Seconds()
}

// TrackSpan starts a phase of the run and returns the function that ends it.
func TrackSpan(name string) func() {
	if statsDir == "" {
		return func() {}
	}
	start := time.Now()
	return func() {
		runStatsMu.Lock()
		defer runStatsMu.Unlock()
		runStats.Spans = append(runStats.Spans, Span{name, sinceStart(start), time.Since(start).Seconds()})
	}
}

// track runs one stage of work on the package. Stages must not nest. In a CPU
// profile, the samples of the stage carry its name and the package.
func (n *node) track(stage string, f func()) time.Duration {
	if statsDir == "" {
		f()
		return 0
	}
	start := time.Now()
	pprof.Do(context.Background(), pprof.Labels("stage", stage, "package", n.pkg.PkgPath), func(context.Context) { f() })
	took := time.Since(start)
	n.stats.add(&n.stats.work, stage, took)
	return took
}

// trackWait records the time since start as spent waiting.
func (n *node) trackWait(what string, start time.Time) {
	if statsDir != "" {
		n.stats.add(&n.stats.waits, what, time.Since(start))
	}
}

func (s *nodeStats) add(to *map[string]time.Duration, name string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if *to == nil {
		*to = map[string]time.Duration{}
	}
	(*to)[name] += d
}

func (e *engine) trackAnalyzer(name string, d time.Duration) {
	if statsDir == "" {
		return
	}
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	e.analyzerTime[name] += d.Seconds()
}

// recordStats adds a finished engine to the statistics of the run.
func (e *engine) recordStats() {
	if statsDir == "" {
		return
	}
	es := EngineStats{Analyzers: e.analyzerTime}
	for _, n := range e.nodes {
		p := PackageStats{
			ID: n.pkg.ID, Role: "import", Action: n.stats.action,
			Parts: map[string]string{}, Differs: n.stats.differs,
			Work: seconds(n.stats.work), Waits: seconds(n.stats.waits),
			Start: sinceStart(n.stats.start), Ready: sinceStart(n.stats.ready), End: sinceStart(n.stats.end),
		}
		switch {
		case n.initial:
			p.Role = "lint"
		case n.checkOnly:
			p.Role = "check"
		}
		if n.stats.own != (cache.Digest{}) {
			p.Own = hex.EncodeToString(n.stats.own[:8])
		}
		if n.err != nil {
			p.Action = "failed"
		}
		for _, d := range n.direct {
			p.Imports = append(p.Imports, d.index)
		}
		for name, sum := range n.summary.Parts {
			p.Parts[name] = hex.EncodeToString(sum[:8])
		}
		es.Packages = append(es.Packages, p)
	}
	runStatsMu.Lock()
	defer runStatsMu.Unlock()
	runStats.Engines = append(runStats.Engines, es)
}

func seconds(m map[string]time.Duration) map[string]float64 {
	s := make(map[string]float64, len(m))
	for k, d := range m {
		s[k] = d.Seconds()
	}
	return s
}

// WriteStats writes the statistics of the run if [EnvStats] asks for them.
func WriteStats() error {
	if statsDir == "" {
		return nil
	}
	runStatsMu.Lock()
	defer runStatsMu.Unlock()
	runStats.GOOS = build.Default.GOOS
	runStats.Procs = runtime.GOMAXPROCS(-1)
	runStats.Seconds = time.Since(processStart).Seconds()
	runStats.CPU = cpuClasses()

	data, err := json.Marshal(runStats)
	if err != nil {
		return fmt.Errorf("encode statistics: %w", err)
	}
	if err := os.MkdirAll(statsDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(statsDir, runStats.GOOS+".json"), data, 0o644)
}

// cpuClasses returns how the process spent its CPU time.
func cpuClasses() map[string]float64 {
	runtime.GC() // the runtime updates these metrics once per collection
	samples := []metrics.Sample{
		{Name: "/cpu/classes/user:cpu-seconds"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/idle:cpu-seconds"},
	}
	metrics.Read(samples)
	cpu := map[string]float64{}
	for _, s := range samples {
		if s.Value.Kind() == metrics.KindFloat64 {
			name := strings.TrimPrefix(s.Name, "/cpu/classes/")
			name, _, _ = strings.Cut(name, ":")
			cpu[strings.TrimSuffix(name, "/total")] = s.Value.Float64()
		}
	}
	return cpu
}
