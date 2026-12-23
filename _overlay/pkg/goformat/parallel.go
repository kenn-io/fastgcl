package goformat

import (
	"bytes"
	"io"
	"os"
	"runtime"
	"sync"
)

// fileResult collects what formatting a file produced. Nothing takes effect
// until its turn comes, so a failure leaves all later files alone.
type fileResult struct {
	bytes.Buffer // the diff
	write        func() error
	err          error
}

// processFiles formats files in parallel. Diffs and changed files are written
// in the order of files, up to the first error in that order. All work has
// ended when it returns.
func (c *Runner) processFiles(files []string, stdout io.Writer) error {
	results := make([]chan *fileResult, len(files))
	for i := range results {
		results[i] = make(chan *fileResult, 1)
	}

	// Each file holds a slot until its result is written, which bounds the
	// results kept in memory when the first file is slow.
	slots := make(chan struct{}, 8*runtime.GOMAXPROCS(0))
	cpu := make(chan struct{}, runtime.GOMAXPROCS(0))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(stop)

	wg.Go(func() {
		for i, path := range files {
			select {
			case slots <- struct{}{}:
			case <-stop:
				return
			}
			wg.Go(func() {
				select {
				case cpu <- struct{}{}:
				case <-stop:
					return
				}
				defer func() { <-cpu }()
				r := &fileResult{}
				r.err = c.processFile(path, r)
				results[i] <- r
			})
		}
	})

	for _, ch := range results {
		r := <-ch
		if _, err := stdout.Write(r.Bytes()); err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		if r.write != nil {
			if err := r.write(); err != nil {
				return err
			}
		}
		<-slots
	}
	return nil
}

func (c *Runner) processFile(path string, r *fileResult) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return c.process(path, r, in)
}

// writeFile replaces a file, when its turn comes if out is a fileResult.
func writeFile(out io.Writer, path string, data []byte, perm os.FileMode) error {
	if r, ok := out.(*fileResult); ok {
		r.write = func() error { return os.WriteFile(path, data, perm) }
		return nil
	}
	return os.WriteFile(path, data, perm)
}
