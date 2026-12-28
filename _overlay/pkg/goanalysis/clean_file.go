package goanalysis

import (
	"fmt"
	"path/filepath"
	"sync/atomic"

	"github.com/golangci/golangci-lint/v2/internal/cache"
)

// fileCache is the cache of the current run.
var fileCache atomic.Pointer[cache.Cache]

// CleanFile remembers that a check of one file, which depends only on the
// file's content, the configuration, go.mod and the system, found nothing. An edit in a
// large package then rechecks one file instead of all of them.
type CleanFile struct {
	key cache.Digest
	c   *cache.Cache
}

// NewCleanFile identifies a check of a file.
func NewCleanFile(check, filename string, content []byte) CleanFile {
	c := fileCache.Load()
	if c == nil {
		return CleanFile{}
	}
	h, err := cache.NewDigest("clean file")
	if err != nil {
		return CleanFile{}
	}
	// goimports looks for packages if an import is missing.
	fmt.Fprintf(h, "%s\n%s\n%s\n%x\n", check, filepath.Base(filename), cache.GoModDigest(false), cache.System())
	h.Write(content)
	return CleanFile{key: h.Sum(), c: c}
}

// Known reports whether an earlier run found the file clean.
func (f CleanFile) Known() bool {
	if f.c == nil {
		return false
	}
	_, err := f.c.GetBlob(f.key)
	return err == nil
}

// Save records that the file is clean.
func (f CleanFile) Save() {
	if f.c != nil {
		_ = f.c.PutBlob(f.key, nil) // a miss only costs time
	}
}
