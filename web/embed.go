// Package web embeds the demo client (D10). It is a convenience for the demo video and
// is outside the assessed scope: the backend is the deliverable.
package web

import (
	"embed"
	"io/fs"
)

//go:embed demo
var files embed.FS

// Demo returns the demo client's files, rooted at web/demo.
func Demo() fs.FS {
	sub, err := fs.Sub(files, "demo")
	if err != nil {
		panic(err)
	}
	return sub
}
