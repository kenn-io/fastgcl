package goanalysis

import (
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
)

// auditedPlugins are the modules of plugins whose analyzers observe no more
// than engine_uses.go accounts for.
var auditedPlugins = []string{"go.kenn.io/kit"}

var (
	uncheckedMu sync.Mutex
	unchecked   = map[*analysis.Analyzer]bool{}
)

// MarkPlugin records that a plugin provides the analyzers. The function that
// the plugin registered identifies it, or nil for one loaded from a file. What
// matters is who chose the analyzers. Their code can come from any module.
func MarkPlugin(constructor any, analyzers []*analysis.Analyzer) {
	if constructor != nil && isAudited(constructor) {
		return
	}
	uncheckedMu.Lock()
	defer uncheckedMu.Unlock()
	for _, a := range analyzers {
		unchecked[a] = true
	}
}

func isAudited(constructor any) bool {
	fn := runtime.FuncForPC(reflect.ValueOf(constructor).Pointer())
	return fn != nil && slices.ContainsFunc(auditedPlugins, func(module string) bool {
		return strings.HasPrefix(fn.Name(), module+"/") || strings.HasPrefix(fn.Name(), module+".")
	})
}

func isUnchecked(a *analysis.Analyzer) bool {
	uncheckedMu.Lock()
	defer uncheckedMu.Unlock()
	return unchecked[a]
}
