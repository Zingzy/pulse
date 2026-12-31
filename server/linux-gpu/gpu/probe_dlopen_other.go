//go:build !linux || !cgo

package gpu

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func probeSharedLibrary(soname, _ string) (bool, string) {
	if runtime.GOOS != "linux" {
		return false, "non-linux host"
	}
	dirs := []string{}
	if ldPath := os.Getenv("LD_LIBRARY_PATH"); ldPath != "" {
		for _, p := range strings.Split(ldPath, ":") {
			if p != "" {
				dirs = append(dirs, p)
			}
		}
	}
	dirs = append(
		dirs,
		"/usr/lib",
		"/usr/lib64",
		"/usr/lib/x86_64-linux-gnu",
		"/usr/lib/aarch64-linux-gnu",
		"/lib/x86_64-linux-gnu",
		"/lib/aarch64-linux-gnu",
		"/usr/local/lib",
	)
	for _, d := range dirs {
		candidate := filepath.Join(d, soname)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return true, "found at " + candidate + " (CGO_ENABLED=0 scan)"
		}
	}
	return false, "not found in standard library paths (CGO_ENABLED=0)"
}
