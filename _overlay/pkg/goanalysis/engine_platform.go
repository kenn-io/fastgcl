package goanalysis

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/go/packages"

	"github.com/golangci/golangci-lint/v2/internal/cache"
)

// The platforms command lints the module on a base system, and on each other
// system only what can have other findings there. The lint package compares the
// files. A package with the same files can still import one that differs. Most
// such packages use nothing that does, and the findings are the same then.
//
// So the process of the base system writes to a file what each package depends
// on: the uses of a record, see engine_uses.go. The other processes compare the
// digests of these uses with their own. If all are equal, the package is only
// type checked.
//
// Packages that count as a whole are compared only if they are local or import a
// local one. The standard library differs nearly everywhere, and so do some
// downloaded modules, so a finding that differs because of them can be missed.

// EnvObservedOut and EnvObservedIn name the file in the process of the base
// system and in the others.
const (
	EnvObservedOut = "GCL_OBSERVED_OUT"
	EnvObservedIn  = "GCL_OBSERVED_IN"
)

// ObservedEnd is appended to the name of the file to name another one, which
// exists once nothing more will be written.
const ObservedEnd = ".end"

// IsLocal reports whether pkg belongs to the main module or to one that a local
// directory replaces. Its source can change without a new version.
func IsLocal(pkg *packages.Package) bool {
	m := pkg.Module
	return m != nil && (m.Main || m.Replace != nil && m.Replace.Version == "")
}

// checkOnly holds packages to type check without linting them, and compared
// those to lint only if they depend on something that differs on the base system.
var checkOnly, compared []*packages.Package

// SetPlatform says how the next analysis relates to that of the base system. It
// also type checks the packages in check, tests and function bodies included, and
// reports their errors. The packages in compare are among those to lint.
func SetPlatform(check, compare []*packages.Package) { checkOnly, compared = check, compare }

// observedMessage is one entry of the file.
type observedMessage struct {
	Engine cache.Digest

	Packages []string // to come, if it is the first message of the engine
	Package  *observed
}

// observed says what the findings of a package depend on.
type observed struct {
	ID          string
	Files       cache.Digest // see node.files
	Known       bool         // whether the rest is set
	Shared      cache.Digest // see node.shared
	Identifiers []string
	Uses        []use
}

// identity tells engines with other analyzers apart.
func (e *engine) identity() cache.Digest {
	var names []string
	for _, a := range e.analyzers {
		names = append(names, a.Name)
	}
	slices.Sort(names)
	return digestOf("engine", []byte(strings.Join(names, "\n")))
}

// observedWriter writes the file.
type observedWriter struct {
	mu   sync.Mutex
	file *os.File
}

var observedOut = sync.OnceValue(func() *observedWriter {
	name := os.Getenv(EnvObservedOut)
	if name == "" {
		return nil
	}
	file, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil // the others lint more
	}
	return &observedWriter{file: file}
})

func (w *observedWriter) write(m observedMessage) {
	var b bytes.Buffer
	b.Write(make([]byte, 4))
	if err := gob.NewEncoder(&b).Encode(m); err != nil {
		return // the others wait until this process ends
	}
	binary.BigEndian.PutUint32(b.Bytes(), uint32(b.Len()-4))
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.file.Write(b.Bytes())
}

// announce tells the other systems which packages will follow.
func (e *engine) announce() {
	w := observedOut()
	if w == nil {
		return
	}
	ids := []string{}
	for _, n := range e.nodes {
		if n.initial {
			ids = append(ids, n.pkg.ID)
		}
	}
	w.write(observedMessage{Engine: e.identity(), Packages: ids})
}

// tellObserved tells the other systems what the findings of the package depend
// on. Only the first call has an effect.
func (n *node) tellObserved() {
	w := observedOut()
	if w == nil || !n.initial || n.told {
		return
	}
	n.told = true
	o := &observed{ID: n.pkg.ID, Files: n.files}
	switch {
	case n.err != nil:
	case n.usesKnown:
		o.Known, o.Uses = true, n.uses
	case n.fromCache:
		if r := n.findRecord("issues"); r != nil {
			o.Known, o.Uses = true, r.Uses
		}
	}
	if o.Known {
		o.Shared, o.Identifiers = n.shared(), n.identifiers
	}
	w.write(observedMessage{Engine: n.e.identity(), Package: o})
}

// observedReader follows the file while the base system writes it.
type observedReader struct {
	mu      sync.Mutex
	changed *sync.Cond
	engines map[cache.Digest]*observedEngine
	ended   bool
}

type observedEngine struct {
	expected map[string]bool // nil until the engine starts
	packages map[string]*observed
}

var observedIn = sync.OnceValue(func() *observedReader {
	name := os.Getenv(EnvObservedIn)
	if name == "" {
		return nil
	}
	r := &observedReader{engines: map[cache.Digest]*observedEngine{}}
	r.changed = sync.NewCond(&r.mu)
	go r.follow(name)
	return r
})

func (r *observedReader) follow(name string) {
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.ended = true
		r.changed.Broadcast()
	}()
	file, err := os.Open(name)
	if err != nil {
		return
	}
	defer file.Close()

	parent := os.Getppid()
	var pending []byte
	for {
		// Nobody is left to write the end if the parent is gone.
		_, err := os.Stat(name + ObservedEnd)
		last := err == nil || os.Getppid() != parent
		data, err := io.ReadAll(file)
		if err != nil {
			return
		}
		pending = append(pending, data...)
		for len(pending) >= 4 {
			size := int(binary.BigEndian.Uint32(pending))
			if len(pending)-4 < size {
				break
			}
			var m observedMessage
			if err := gob.NewDecoder(bytes.NewReader(pending[4 : 4+size])).Decode(&m); err != nil {
				return
			}
			pending = pending[4+size:]
			r.add(m)
		}
		if last {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *observedReader) engine(id cache.Digest) *observedEngine {
	e := r.engines[id]
	if e == nil {
		e = &observedEngine{packages: map[string]*observed{}}
		r.engines[id] = e
	}
	return e
}

func (r *observedReader) add(m observedMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.engine(m.Engine)
	if m.Package != nil {
		e.packages[m.Package.ID] = m.Package
	} else {
		e.expected = map[string]bool{}
		for _, id := range m.Packages {
			e.expected[id] = true
		}
	}
	r.changed.Broadcast()
}

// wait returns what the base system observed of a package, or nil if it does
// not lint the package.
func (r *observedReader) wait(engine cache.Digest, id string) *observed {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		e := r.engine(engine)
		if o := e.packages[id]; o != nil {
			return o
		}
		if r.ended || e.expected != nil && !e.expected[id] {
			return nil
		}
		r.changed.Wait()
	}
}

// compareWithBase decides whether to lint a package that is the same on the base
// system but imports one that is not.
func (n *node) compareWithBase() {
	waiting := time.Now()
	o := observedIn().wait(n.e.identity(), n.pkg.ID)
	n.trackWait("base system", waiting)
	n.track("compare systems", func() { n.stats.differs = n.differsFrom(o) })
	if n.stats.differs != "" {
		return
	}
	n.initial, n.checkOnly = false, true
	if !n.imported {
		n.needFacts = false
	}
}

// differsFrom returns something that the findings depend on and that is not the
// same on the base system, or nothing if they are the same.
func (n *node) differsFrom(o *observed) string {
	switch {
	case o == nil:
		return "not linted on the base system"
	case !o.Known:
		return "unknown on the base system"
	case !n.recordsUsable():
		return "unknown on this system"
	case o.Files != n.files:
		return "files"
	case o.Shared != n.shared():
		return "imports as a whole"
	}
	current := n.trackedPackages()
	visible := n.methodsVisible(o.Identifiers)
	for _, u := range o.Uses {
		if digest, ok := n.digestUse(current, u, visible); !ok || digest != u.Digest {
			return fmt.Sprintf("%s.%s", u.Path, u.Name)
		}
	}
	return ""
}

// shared covers what outside does, but only for imports that belong to the
// comparison of systems.
func (n *node) shared() cache.Digest {
	return n.covering("shared", func(d *node) bool { return IsLocal(d.pkg) || d.closure.overlaps(n.e.local) })
}
