package printers

import (
	"os"
	"path/filepath"
	"strings"
)

// EnvReportSystem makes a run add the name of its operating system to the names
// of its report files. Several runs would otherwise overwrite each other's.
const EnvReportSystem = "GCL_REPORT_SYSTEM"

func reportPath(path string) string {
	system := os.Getenv(EnvReportSystem)
	if system == "" {
		return path
	}
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return path // a device or a pipe
	}
	ext := filepath.Ext(path)
	return strings.TrimSuffix(path, ext) + "." + system + ext
}
