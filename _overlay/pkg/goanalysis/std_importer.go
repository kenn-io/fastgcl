package goanalysis

import (
	"fmt"
	"go/importer"
	"go/types"
	"sync"
	"sync/atomic"
)

// stdPackages holds the standard library packages of the current run by path,
// or a nil map if the run loads no types.
var stdPackages atomic.Pointer[map[string]*node]

var (
	compiledMu sync.Mutex // the importer is not safe for concurrent use
	compiled   = sync.OnceValue(importer.Default)
)

// StdImporter returns an importer that finds what [go/importer.Default] finds
// in a module, which is the standard library and nothing else. It returns the
// types the engine already loaded for the imports of the analyzed package,
// where importer.Default compiles the packages for their export data. If no
// linter of the run needs types, there are none to return and it compiles too.
func StdImporter() types.Importer {
	return importerFunc(func(path string) (*types.Package, error) {
		if path == unsafePkgName {
			return types.Unsafe, nil
		}
		std := stdPackages.Load()
		if std == nil || *std == nil {
			compiledMu.Lock()
			defer compiledMu.Unlock()
			return compiled().Import(path)
		}
		if n := (*std)[path]; n != nil && n.loaded.Load() {
			return n.exported, nil
		}
		return nil, fmt.Errorf("can't find import: %q", path)
	})
}
