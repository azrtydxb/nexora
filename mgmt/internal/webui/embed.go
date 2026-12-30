// Package webui serves the embedded single-page GUI.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// Handler serves the files of the built GUI. Paths without a file extension get index.html
// (client-side routes), which is never cached so a new release is picked up immediately. basePath is
// where browsers find the GUI ("" at the root, else like "/dns-filter"); index.html is rewritten to it.
func Handler(basePath string) http.Handler {
	root, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // the embed directive guarantees dist exists
	}
	files := http.FileServerFS(root)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if path.Ext(p) != "" && p != "index.html" {
			files.ServeHTTP(w, r)
			return
		}
		index, err := fs.ReadFile(root, "index.html")
		if err != nil {
			http.Error(w, "GUI not built", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(rebase(index, basePath))
	})
}

// rebase turns the build's relative asset URLs into absolute ones, which client-side routes of any
// depth need, and tells the GUI its base path. A <base> element would do both, but the base-uri
// policy of an embedding page's Content-Security-Policy commonly forbids it.
func rebase(index []byte, basePath string) []byte {
	return []byte(strings.NewReplacer(
		`="./`, `="`+basePath+`/`,
		`name="nexora-base" content=""`, `name="nexora-base" content="`+basePath+`"`,
	).Replace(string(index)))
}
