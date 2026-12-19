// Package ui is the browser editor the engine serves at /ui/ when an operator
// turns it on (workflow serve --ui, ADR-0039). It is static files only: the
// page reads and writes through the /v1 API with the person's own bearer
// token, so it adds no route that decides anything and no authority.
//
// The files are plain ES2022 with no build step, and Flowit is vendored as its
// dist with the checksums of its release, so `go install` stays reproducible
// and nothing is fetched at build time.
package ui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed static
var static embed.FS

// Prefix is where the editor is mounted. The page addresses its own files
// relative to it and the API absolutely (/v1/...), so it needs the API on the
// same origin.
const Prefix = "/ui/"

// CSP is the policy every answer under /ui/ carries. The token lives in
// sessionStorage, so script running in the page could read it: no inline
// script or style, no other origin to load from or talk to, no framing. Flowit
// sets styles only through the CSSOM (el.style), which style-src does not
// govern, so 'unsafe-inline' is not needed for it either.
const CSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// Files is the embedded tree as it is served, for tests and for a host that
// mounts the editor itself.
func Files() fs.FS {
	sub, err := fs.Sub(static, "static")
	if err != nil {
		// The directive above guarantees the directory; reaching this is a
		// build that lost it, which must not serve an empty editor.
		panic(err)
	}
	return sub
}

// Handler serves the editor under Prefix. Only GET and HEAD: the page holds
// no data and takes none, so any other method is a mistake or a probe.
func Handler() http.Handler {
	files := http.StripPrefix(strings.TrimSuffix(Prefix, "/"), http.FileServer(http.FS(Files())))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", CSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		// The editor and the engine are one version; a cached page from the
		// last release could read a blueprint_version it does not know.
		h.Set("Cache-Control", "no-cache")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == strings.TrimSuffix(Prefix, "/") {
			// Not permanent: an operator may turn --ui off again, and a
			// browser would keep a 301 for a path that then belongs to the API.
			http.Redirect(w, r, Prefix, http.StatusFound)
			return
		}
		// A directory listing would show the vendored tree to anyone; the
		// only directory with an index is the root.
		if strings.HasSuffix(r.URL.Path, "/") && r.URL.Path != Prefix {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})
}

// Mount puts the editor in front of next: /ui and /ui/ go to the editor
// (no token, static files), everything else to next unchanged.
func Mount(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	ui := Handler()
	mux.Handle(Prefix, ui)
	mux.Handle(strings.TrimSuffix(Prefix, "/"), ui)
	mux.Handle("/", next)
	return mux
}
