package processors

import (
	"bytes"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"runtime"
	"slices"
	"sync"

	"github.com/golangci/golangci-lint/v2/pkg/result"
)

// nolintFile is what the filter needs to know about a file. The syntax trees are
// large, so only the workers that parse them hold any.
type nolintFile struct {
	ranges  []ignoredRange
	unknown map[string]bool // names of linters that do not exist
	forget  bool            // drop the unknown names of earlier files
}

// readNolintFiles finds the nolint comments of the files that the issues are in.
func (p *NolintFilter) readNolintFiles(issues []*result.Issue) map[string]nolintFile {
	files := map[string]nolintFile{}
	for _, issue := range issues {
		files[issue.FilePath()] = nolintFile{}
	}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, runtime.GOMAXPROCS(0))
	)
	for _, path := range slices.Collect(maps.Keys(files)) {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			f := p.readNolintFile(path)
			mu.Lock()
			defer mu.Unlock()
			files[path] = f
		})
	}
	wg.Wait()
	return files
}

func (p *NolintFilter) readNolintFile(path string) nolintFile {
	src, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(src, []byte("nolint")) {
		return nolintFile{}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nolintFile{} // typecheck reports it
	}

	// "nolint:all" replaces the set of unknown names, and then the mark is gone.
	const mark = "\x00"
	own := *p
	own.unknownLintersSet = map[string]bool{mark: true}
	ranges := own.buildIgnoredRangesForFile(file, fset, path)
	forget := !own.unknownLintersSet[mark]
	delete(own.unknownLintersSet, mark)
	return nolintFile{ranges, own.unknownLintersSet, forget}
}

// addNolintFile returns the ranges of a file and takes over its unknown names.
func (p *NolintFilter) addNolintFile(f nolintFile) []ignoredRange {
	if f.forget {
		p.unknownLintersSet = map[string]bool{}
	}
	maps.Copy(p.unknownLintersSet, f.unknown)
	return f.ranges
}
