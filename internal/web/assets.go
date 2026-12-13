package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strings"
)

// assetHashes maps each file under static/ to a short hash of its contents. Pages link assets with
// that hash in the URL, so browsers can keep them forever and a new build still reaches them.
var assetHashes = hashAssets()

func hashAssets() map[string]string {
	m := map[string]string{}
	fs.WalkDir(assets, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(assets, path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		m[strings.TrimPrefix(path, "static/")] = hex.EncodeToString(sum[:6])
		return nil
	})
	return m
}

// AssetURL is the versioned path of a static file, such as "brand/logo.svg".
func AssetURL(name string) string {
	h, ok := assetHashes[name]
	if !ok {
		panic("web: no static asset " + name)
	}
	return "/static/" + name + "?v=" + h
}

// staticHandler serves embedded assets. A request carrying the current hash is cached for a year;
// any other request revalidates against the ETag, so old and hand-typed URLs still get fresh bytes.
func staticHandler() http.Handler {
	sub, _ := fs.Sub(assets, "static")
	files := http.StripPrefix("/static/", http.FileServerFS(sub))
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if h, ok := assetHashes[strings.TrimPrefix(r.URL.Path, "/static/")]; ok {
			rw.Header().Set("ETag", `"`+h+`"`)
			if r.URL.Query().Get("v") == h {
				rw.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				rw.Header().Set("Cache-Control", "no-cache")
			}
		}
		files.ServeHTTP(rw, r)
	})
}
