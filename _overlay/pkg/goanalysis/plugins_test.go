package goanalysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/assign"
	"golang.org/x/tools/go/analysis/passes/bools"
)

func newUncheckedPlugin() {}

// An unchecked plugin can register an analyzer of one of its dependencies.
func TestPluginAnalyzersFromOtherModules(t *testing.T) {
	usesRecords := func(analyzers ...*analysis.Analyzer) bool {
		return newEngine(nil, nil, LoadModeTypesInfo, nil, analyzers).records
	}
	assert.True(t, usesRecords(assign.Analyzer, bools.Analyzer))

	MarkPlugin(newUncheckedPlugin, []*analysis.Analyzer{bools.Analyzer})
	assert.False(t, usesRecords(assign.Analyzer, bools.Analyzer))
	assert.True(t, usesRecords(assign.Analyzer), "the plugin is not enabled")

	wrapper := &analysis.Analyzer{Name: "wrapper", Run: assign.Analyzer.Run, Requires: []*analysis.Analyzer{bools.Analyzer}}
	assert.False(t, usesRecords(wrapper), "it needs an analyzer of the plugin")
}
