// Package webui embeds the dashboard's built single-page app. The assets in
// dist/ are produced by `npm run build` in web/; a placeholder index.html
// keeps `go build` working before the frontend has been built once.
package webui

import (
	"embed"
	"io/fs"
)

// dist holds the compiled dashboard bundle under its directory name.
//
//go:embed all:dist
var dist embed.FS

// Dist is the bundle rooted at dist/, so handlers address files as
// "index.html" rather than "dist/index.html".
var Dist fs.FS = mustSub()

func mustSub() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}
