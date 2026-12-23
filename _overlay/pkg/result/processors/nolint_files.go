package processors

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"runtime"
	"slices"
	"sync"

	"github.com/golangci/golangci-lint/v2/pkg/result"
)

type parsedFile struct {
	fset *token.FileSet
	file *ast.File // nil if the file has no nolint comment, or is not valid
}

// parseNolintFiles parses the files that the issues are in.
func parseNolintFiles(issues []*result.Issue) map[string]parsedFile {
	files := map[string]parsedFile{}
	for _, issue := range issues {
		files[issue.FilePath()] = parsedFile{}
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
			parsed := parseNolintFile(path)
			mu.Lock()
			defer mu.Unlock()
			files[path] = parsed
		})
	}
	wg.Wait()
	return files
}

func parseNolintFile(path string) parsedFile {
	src, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(src, []byte("nolint")) {
		return parsedFile{}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return parsedFile{} // typecheck reports it
	}
	return parsedFile{fset, file}
}
