//go:build embed

// Package ui bundles the server-rendered templates and the built static
// assets. Build with `-tags embed` (see `just build-prod`) to compile them
// into the binary; without the tag they are read from disk for live reload.
package ui

import (
	"embed"
	"io/fs"
)

//go:embed views partials dist
var files embed.FS

// FS exposes views/, partials/ and dist/ rooted at the ui/ directory.
var FS fs.FS = files

// Embedded reports whether assets are compiled in. When false, templates are
// re-parsed on every request so edits show up without a rebuild.
const Embedded = true
