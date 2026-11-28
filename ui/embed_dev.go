//go:build !embed

package ui

import (
	"io/fs"
	"os"
	"path/filepath"
)

// FS reads templates and assets from the working tree so template edits are
// picked up without recompiling. Set by devFS below.
var FS fs.FS = devFS()

// Embedded is false in development builds; see embed_prod.go.
const Embedded = false

// devFS locates the ui/ directory relative to the process working directory.
// The server is normally run from the repository root, but walking up a few
// levels keeps `go test ./internal/...` working too.
func devFS() fs.FS {
	dir, err := os.Getwd()
	if err != nil {
		return os.DirFS("ui")
	}

	for range 5 {
		candidate := filepath.Join(dir, "ui")
		if info, err := os.Stat(filepath.Join(candidate, "views")); err == nil && info.IsDir() {
			return os.DirFS(candidate)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	return os.DirFS("ui")
}
