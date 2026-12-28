package cache

import (
	"bytes"
	"encoding/gob"
	"errors"
	"sync/atomic"

	"github.com/golangci/golangci-lint/v2/internal/go/cache"
)

// Digest is a content hash.
type Digest = [cache.HashSize]byte

type goModDigests struct{ full, settings string }

var goMod atomic.Pointer[goModDigests]

// SetGoMod records the digests of the main go.mod, with and without its
// requirements.
func SetGoMod(full, settings string) { goMod.Store(&goModDigests{full, settings}) }

// GoModDigest identifies the main go.mod. Without requirements it covers what
// most linters read, such as the module path and Go version, and stays the
// same when a dependency is updated.
func GoModDigest(requirements bool) string {
	d := goMod.Load()
	switch {
	case d == nil:
		return ""
	case requirements:
		return d.full
	default:
		return d.settings
	}
}

var system atomic.Pointer[[]byte]

// SetSystem records a digest of the Go settings for the target system.
func SetSystem(digest []byte) { system.Store(&digest) }

// System returns what SetSystem recorded.
func System() []byte {
	if d := system.Load(); d != nil {
		return *d
	}
	return nil
}

// NewDigest returns a hash of kind, salted with the binary version and
// configuration, but not with the target system. [cache.NewHash] uses its name only for debugging.
func NewDigest(kind string) (*cache.Hash, error) {
	h, err := cache.NewHash(kind)
	if err != nil {
		return nil, err
	}
	_, err = h.Write([]byte(kind + "\n"))
	return h, err
}

// FileDigest returns the content hash of a file.
func (c *Cache) FileDigest(path string) (Digest, error) { return c.fileHash(path) }

// PutBlob stores raw bytes under key.
func (c *Cache) PutBlob(key Digest, data []byte) error {
	return c.putBytes(key, bytes.NewBuffer(data))
}

// GetBlob returns the bytes stored under key, or [ErrMissing].
func (c *Cache) GetBlob(key Digest) ([]byte, error) {
	b, err := c.getBytes(key)
	if err != nil && cache.IsErrMissing(err) {
		return nil, ErrMissing
	}
	return b, err
}

// PutGob stores the gob encoding of v under key.
func (c *Cache) PutGob(key Digest, v any) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		return err
	}
	return c.putBytes(key, &buf)
}

// GetGob decodes the value stored under key into v and reports whether it was
// found. A corrupt entry counts as missing.
func (c *Cache) GetGob(key Digest, v any) (bool, error) {
	b, err := c.GetBlob(key)
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return gob.NewDecoder(bytes.NewReader(b)).Decode(v) == nil, nil
}
