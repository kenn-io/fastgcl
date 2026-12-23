package commands

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/golangci/golangci-lint/v2/pkg/goanalysis"
)

const statsRows = 20

func (c *runCommand) writeStats() {
	if err := goanalysis.WriteStats(); err != nil {
		c.log.Warnf("Failed to write statistics: %s", err)
	}
}

// newStatsCommand summarizes the statistics that a run wrote.
func newStatsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stats run.json [previous.json]",
		Short: "Summarize the statistics of a run.",
		Long: "Summarize the statistics that a run wrote because " + goanalysis.EnvStats + " was set.\n\n" +
			"With the statistics of the run before it, on the same cache, also show why\n" +
			"packages were analyzed again.",
		Args:         cobra.RangeArgs(1, 2),
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, args []string) error {
			var runs [2]goanalysis.RunStats
			for i, path := range args {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(data, &runs[i]); err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			reportRun(w, &runs[0])
			for i, e := range runs[0].Engines {
				reportEngine(w, e)
				if len(args) == 2 && i < len(runs[1].Engines) {
					reportCauses(w, e, runs[1].Engines[i])
				}
			}
			return w.Flush()
		},
	}
}

func reportRun(w io.Writer, r *goanalysis.RunStats) {
	fmt.Fprintf(w, "%s\t%.2fs elapsed\t%d procs\n", r.GOOS, r.Seconds, r.Procs)
	for _, name := range slices.Sorted(maps.Keys(r.CPU)) {
		fmt.Fprintf(w, "cpu %s\t%.2fs\n", name, r.CPU[name])
	}
	fmt.Fprintln(w, "\nPHASE\tSTART\tSECONDS")
	slices.SortStableFunc(r.Spans, func(a, b goanalysis.Span) int { return cmp.Compare(a.Start, b.Start) })
	for _, s := range r.Spans {
		fmt.Fprintf(w, "%s\t%.2f\t%.2f\n", s.Name, s.Start, s.Seconds)
	}
}

// tally counts packages and their work.
type tally struct {
	packages int
	seconds  float64
}

func (t *tally) add(seconds float64) {
	t.packages++
	t.seconds += seconds
}

func count[K comparable](m map[K]*tally, key K, seconds float64) {
	if m[key] == nil {
		m[key] = &tally{}
	}
	m[key].add(seconds)
}

func table[K cmp.Ordered](w io.Writer, title string, m map[K]*tally) {
	fmt.Fprintf(w, "\n%s\tPACKAGES\tSECONDS\n", title)
	keys := slices.SortedFunc(maps.Keys(m), func(a, b K) int {
		return cmp.Or(cmp.Compare(m[b].seconds, m[a].seconds), cmp.Compare(a, b))
	})
	for _, k := range keys[:min(len(keys), statsRows)] {
		fmt.Fprintf(w, "%v\t%d\t%.2f\n", k, m[k].packages, m[k].seconds)
	}
}

func work(p goanalysis.PackageStats) float64 {
	var sum float64
	for _, s := range p.Work {
		sum += s
	}
	return sum
}

func reportEngine(w io.Writer, e goanalysis.EngineStats) {
	actions, stages, waits := map[string]*tally{}, map[string]*tally{}, map[string]*tally{}
	analyzers, packages := map[string]*tally{}, map[string]*tally{}
	for _, p := range e.Packages {
		count(actions, p.Role+" "+p.Action, work(p))
		for stage, s := range p.Work {
			count(stages, stage, s)
		}
		for what, s := range p.Waits {
			count(waits, what, s)
		}
		if p.Action == "analyzed" {
			count(packages, p.ID, work(p))
		}
	}
	table(w, "RESULT", actions)
	table(w, "WORK", stages)
	table(w, "WAIT", waits)

	for name, s := range e.Analyzers {
		analyzers[name] = &tally{seconds: s}
	}
	fmt.Fprintln(w, "\nANALYZER\tSECONDS")
	names := slices.SortedFunc(maps.Keys(analyzers), func(a, b string) int {
		return cmp.Or(cmp.Compare(e.Analyzers[b], e.Analyzers[a]), cmp.Compare(a, b))
	})
	for _, name := range names[:min(len(names), statsRows)] {
		fmt.Fprintf(w, "%s\t%.2f\n", name, e.Analyzers[name])
	}
	table(w, "ANALYZED PACKAGE", packages)
	reportChain(w, e)
}

// reportChain prints the imports that delayed the last package: each package
// started after the one below it was ready.
func reportChain(w io.Writer, e goanalysis.EngineStats) {
	last := -1
	for i, p := range e.Packages {
		if p.Action == "analyzed" && (last < 0 || p.End > e.Packages[last].End) {
			last = i
		}
	}
	fmt.Fprintln(w, "\nLAST PACKAGE AND ITS LATEST IMPORTS\tSTART\tREADY\tEND")
	for last >= 0 {
		p := e.Packages[last]
		fmt.Fprintf(w, "%s\t%.2f\t%.2f\t%.2f\n", p.ID, p.Start, p.Ready, p.End)
		last = -1
		for _, i := range p.Imports {
			d := e.Packages[i]
			if d.Action == "analyzed" && (last < 0 || d.Ready > e.Packages[last].Ready) {
				last = i
			}
		}
	}
}

// cause is an input of a package's cache key that changed.
type cause struct{ pkg, part string }

type effect struct {
	all, only, indirect tally
	edited              bool
}

func edited(old, p goanalysis.PackageStats) bool {
	return old.Own != "" && p.Own != "" && old.Own != p.Own
}

// reportCauses compares with the previous run on the same cache.
func reportCauses(w io.Writer, e, prev goanalysis.EngineStats) {
	before := map[string]goanalysis.PackageStats{}
	for _, p := range prev.Packages {
		before[p.ID] = p
	}
	changed := make([][]string, len(e.Packages)) // parts, by package
	for i, p := range e.Packages {
		old, ok := before[p.ID]
		if !ok {
			continue // its importers changed too
		}
		for _, parts := range []map[string]string{p.Parts, old.Parts} {
			for name := range parts {
				if p.Parts[name] != old.Parts[name] && !slices.Contains(changed[i], name) {
					changed[i] = append(changed[i], name)
				}
			}
		}
	}

	reasons, effects := map[string]*tally{}, map[cause]*effect{}
	for i, p := range e.Packages {
		if p.Action != "analyzed" {
			continue
		}
		s := work(p)
		old, ok := before[p.ID]
		switch {
		case !ok:
			count(reasons, "new package", s)
			continue
		case edited(old, p):
			count(reasons, "own files or settings", s)
			continue
		}
		var causes []cause
		seen := map[int]bool{}
		var visit func(i int)
		visit = func(i int) {
			for _, d := range e.Packages[i].Imports {
				if seen[d] {
					continue
				}
				seen[d] = true
				for _, part := range changed[d] {
					c := cause{e.Packages[d].ID, part}
					causes = append(causes, c)
					if effects[c] == nil {
						effects[c] = &effect{edited: edited(before[c.pkg], e.Packages[d])}
					}
					effects[c].all.add(s)
					if !slices.Contains(p.Imports, d) {
						effects[c].indirect.add(s)
					}
				}
				visit(d)
			}
		}
		visit(i)
		switch len(causes) {
		case 0:
			count(reasons, "not in the cache", s)
		case 1:
			effects[causes[0]].only.add(s)
			fallthrough
		default:
			count(reasons, "imports only", s)
		}
	}
	table(w, "WHY ANALYZED", reasons)

	fmt.Fprintln(w, "\nCHANGED IMPORT\tPART\tEDITED\tPACKAGES\tSECONDS\tONLY CAUSE\tSECONDS\tINDIRECT\tSECONDS")
	keys := slices.SortedFunc(maps.Keys(effects), func(a, b cause) int {
		return cmp.Or(cmp.Compare(effects[b].all.seconds, effects[a].all.seconds),
			strings.Compare(a.pkg, b.pkg), strings.Compare(a.part, b.part))
	})
	for _, c := range keys[:min(len(keys), statsRows)] {
		f := effects[c]
		fmt.Fprintf(w, "%s\t%s\t%t\t%d\t%.2f\t%d\t%.2f\t%d\t%.2f\n", c.pkg, c.part, f.edited,
			f.all.packages, f.all.seconds, f.only.packages, f.only.seconds, f.indirect.packages, f.indirect.seconds)
	}
}
