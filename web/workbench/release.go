// Package workbench provides the versioned Circle release for the Go server.
package workbench

import (
	"embed"
	"io/fs"
)

//go:embed release/.vite/manifest.json release/assets
var files embed.FS

// Release returns the build-time Vite distribution at its manifest root.
func Release() (fs.FS, error) { return fs.Sub(files, "release") }
