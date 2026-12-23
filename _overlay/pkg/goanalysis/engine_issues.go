package goanalysis

import (
	"golang.org/x/tools/go/packages"

	"github.com/golangci/golangci-lint/v2/internal/cache"
	"github.com/golangci/golangci-lint/v2/pkg/result"
)

// loadIssues reads the findings of a linted package from the cache.
func (n *node) loadIssues() bool {
	var encoded []EncodingIssue
	found, err := n.e.cache.GetGob(n.subkey("issues"), &encoded)
	if err != nil {
		n.e.log.Warnf("Failed to read issues of %s: %s", n.pkg.PkgPath, err)
	}
	if !found {
		return false
	}
	n.setCachedIssues(encoded)
	return true
}

func (n *node) setCachedIssues(encoded []EncodingIssue) {
	n.cachedIssues = encoded
	for _, i := range encoded {
		n.issues = append(n.issues, &result.Issue{
			FromLinter:           i.FromLinter,
			Text:                 i.Text,
			Severity:             i.Severity,
			Pos:                  cache.AbsolutionPosition(n.pkg.Module, i.Pos),
			LineRange:            i.LineRange,
			SuggestedFixes:       i.SuggestedFixes,
			Pkg:                  n.pkg,
			ExpectNoLint:         i.ExpectNoLint,
			ExpectedNoLintLinter: i.ExpectedNoLintLinter,
		})
	}
}

func (e *engine) cachedIssues() []*result.Issue {
	var issues []*result.Issue
	for _, n := range e.nodes {
		if n.fromCache {
			issues = append(issues, n.issues...)
		}
	}
	return issues
}

// saveIssues caches the findings of each newly analyzed package. A package
// with errors is left out, so the next run reports them again.
func (e *engine) saveIssues(issues []*result.Issue) {
	perPkg := map[*packages.Package][]EncodingIssue{}
	for _, i := range issues {
		perPkg[i.Pkg] = append(perPkg[i.Pkg], EncodingIssue{
			FromLinter:           i.FromLinter,
			Text:                 i.Text,
			Severity:             i.Severity,
			Pos:                  cache.RelativePosition(i.Pkg.Module, i.Pos),
			LineRange:            i.LineRange,
			SuggestedFixes:       i.SuggestedFixes,
			ExpectNoLint:         i.ExpectNoLint,
			ExpectedNoLintLinter: i.ExpectedNoLintLinter,
		})
	}
	for _, n := range e.nodes {
		if !n.initial || n.fromCache || n.err != nil {
			continue
		}
		n.verifyIssues(perPkg[n.pkg])
		if err := e.cache.PutGob(n.subkey("issues"), perPkg[n.pkg]); err != nil {
			e.log.Infof("Failed to save issues of %s: %s", n.pkg.PkgPath, err)
		}
		n.saveRecord("issues", record{Issues: perPkg[n.pkg]})
	}
	e.cache.Close()
}
