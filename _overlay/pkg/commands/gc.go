package commands

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/golangci/golangci-lint/v2/pkg/lint"
)

// tuneGC trades memory for time: a lint run allocates heavily and exits soon.
// It collects rarely until the heap nears half of the available memory.
// GOGC and GOMEMLIMIT take precedence.
func tuneGC() {
	if os.Getenv("GOGC") != "" || os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	mem := availableMemory()
	if mem == 0 {
		return
	}
	procs, _ := strconv.ParseInt(os.Getenv(lint.EnvProcs), 10, 64)
	debug.SetGCPercent(400)
	debug.SetMemoryLimit(mem / 2 / max(procs, 1))
}

// availableMemory returns the memory of the machine or of the enclosing
// cgroup, whichever is smaller, or 0 if unknown.
func availableMemory() int64 {
	var mem int64
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		if f := bytes.Fields(data); len(f) > 1 && string(f[0]) == "MemTotal:" {
			kb, _ := strconv.ParseInt(string(f[1]), 10, 64)
			mem = kb << 10
		}
	}
	for _, dir := range cgroupDirs() {
		data, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			continue
		}
		if limit, err := strconv.ParseInt(string(bytes.TrimSpace(data)), 10, 64); err == nil && (mem == 0 || limit < mem) {
			mem = limit
		}
	}
	return mem
}

// cgroupDirs returns the cgroup v2 directory of this process and its parents.
func cgroupDirs() []string {
	const root = "/sys/fs/cgroup"
	dirs := []string{root}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return dirs
	}
	for line := range strings.Lines(string(data)) {
		path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::")
		if !ok {
			continue
		}
		for dir := filepath.Join(root, path); len(dir) > len(root); dir = filepath.Dir(dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}
