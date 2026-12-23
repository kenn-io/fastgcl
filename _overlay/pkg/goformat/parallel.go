package goformat

import (
	"bytes"
	"io"
	"os"
	"runtime"
)

// processFiles formats files in parallel. It writes their diffs in the order
// of files, and returns the first error in that order.
func (c *Runner) processFiles(files []string, stdout io.Writer) error {
	type result struct {
		out bytes.Buffer
		err error
	}
	results := make([]chan *result, len(files))
	for i := range results {
		results[i] = make(chan *result, 1)
	}

	// Each file holds a slot until its diff is written, which bounds the
	// diffs kept in memory when the first file is slow.
	slots := make(chan struct{}, 8*runtime.GOMAXPROCS(0))
	cpu := make(chan struct{}, runtime.GOMAXPROCS(0))
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i, path := range files {
			select {
			case slots <- struct{}{}:
			case <-stop:
				return
			}
			go func() {
				cpu <- struct{}{}
				defer func() { <-cpu }()
				r := &result{}
				r.err = c.processFile(path, &r.out)
				results[i] <- r
			}()
		}
	}()

	for _, ch := range results {
		r := <-ch
		if _, err := stdout.Write(r.out.Bytes()); err != nil {
			return err
		}
		if r.err != nil {
			return r.err
		}
		<-slots
	}
	return nil
}

func (c *Runner) processFile(path string, stdout io.Writer) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return c.process(path, stdout, in)
}
