package goanalysis

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/golangci/golangci-lint/v2/internal/cache"
)

// EnvVerify makes a run check the cache instead of trusting it. The packages of
// the main module are analyzed even if a result for them could be reused, and
// the run fails if the two differ.
const EnvVerify = "FASTGCL_VERIFY"

var verifyCache = os.Getenv(EnvVerify) != ""

// expected is what a run would have reused for a package.
type expected struct {
	any       bool
	output    *cache.Digest
	parts     map[string]cache.Digest
	issues    []EncodingIssue
	hasIssues bool
}

// expectSummary remembers a summary that the run would have reused.
func (n *node) expectSummary(sum summary) {
	n.expected.any = true
	if n.imported {
		n.expected.output, n.expected.parts = &sum.Output, sum.Parts
	}
}

func (n *node) expectIssues(issues []EncodingIssue) {
	n.expected.any = true
	n.expected.issues, n.expected.hasIssues = issues, true
}

func (n *node) verifies() bool { return verifyCache && n.inMainModule() }

func (n *node) mismatch(format string, args ...any) {
	n.e.verifyMu.Lock()
	defer n.e.verifyMu.Unlock()
	n.e.mismatches = append(n.e.mismatches, n.pkg.ID+": "+fmt.Sprintf(format, args...))
}

// verifyOutput compares what importers can observe.
func (n *node) verifyOutput() {
	if !n.expected.any {
		return
	}
	if n.err != nil {
		n.mismatch("the cached result has no error, but now: %v", n.err)
		return
	}
	if n.expected.output == nil || *n.expected.output == n.output {
		return
	}
	var changed []string
	for name, digest := range n.summary.Parts {
		if n.expected.parts[name] != digest {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	n.mismatch("the cached result differs for importers in: %s", strings.Join(changed, ", "))
}

// verifyIssues compares the findings.
func (n *node) verifyIssues(found []EncodingIssue) {
	if !n.expected.hasIssues || n.err != nil {
		return
	}
	count := map[string]int{}
	add := func(issues []EncodingIssue, by int) {
		for _, i := range issues {
			// The taint rules of gosec report different findings from run to run.
			if i.FromLinter == "gosec" && strings.Contains(i.Text, "taint analysis") {
				continue
			}
			count[fmt.Sprintf("%s:%d:%d: %s (%s)", i.Pos.Filename, i.Pos.Line, i.Pos.Column, i.Text, i.FromLinter)] += by
		}
	}
	add(found, 1)
	add(n.expected.issues, -1)
	var lines []string
	for issue, c := range count {
		switch {
		case c > 0:
			lines = append(lines, "the cache would have hidden "+issue)
		case c < 0:
			lines = append(lines, "the cache would have reported "+issue)
		}
	}
	slices.Sort(lines)
	for _, line := range lines {
		n.mismatch("%s", line)
	}
}

// verifyError returns an error that lists all differences.
func (e *engine) verifyError() error {
	if verifyCache {
		packages, findings, total := 0, 0, 0
		for _, n := range e.nodes {
			if !n.inMainModule() {
				continue
			}
			total++
			if n.expected.any {
				packages++
			}
			if n.expected.hasIssues {
				findings++
			}
		}
		// Without cached results a run proves nothing.
		e.log.Warnf("%s: compared cached results of %d of %d packages, with findings for %d", EnvVerify, packages, total, findings)
	}
	if len(e.mismatches) == 0 {
		return nil
	}
	slices.Sort(e.mismatches)
	return fmt.Errorf("%s: %d cached results are wrong, please report this:\n%s", EnvVerify, len(e.mismatches), strings.Join(e.mismatches, "\n"))
}
