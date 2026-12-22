package goanalysis

import (
	"fmt"
	"go/types"
	"sync/atomic"
)

// stdPackages holds the standard library packages of the current run by path.
var stdPackages atomic.Pointer[map[string]*node]

// StdImporter returns an importer that finds what [go/importer.Default] finds
// in a module, which is the standard library and nothing else. It returns the
// types the engine already loaded for the imports of the analyzed package,
// where importer.Default compiles the packages for their export data.
func StdImporter() types.Importer {
	return importerFunc(func(path string) (*types.Package, error) {
		if path == unsafePkgName {
			return types.Unsafe, nil
		}
		if std := stdPackages.Load(); std != nil {
			if n := (*std)[path]; n != nil && n.loaded.Load() {
				return n.pkg.Types, nil
			}
		}
		return nil, fmt.Errorf("can't find import: %q", path)
	})
}
