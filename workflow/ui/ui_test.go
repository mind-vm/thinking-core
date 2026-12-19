package ui

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func serve(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Next", "1")
		w.WriteHeader(http.StatusTeapot)
	})
	rec := httptest.NewRecorder()
	Mount(next).ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestServesTheEditorWithItsHeaders(t *testing.T) {
	for _, path := range []string{"/ui/", "/ui/app.js", "/ui/app.css", "/ui/vendor/flowit/flowit.iife.js"} {
		rec := serve(t, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		h := rec.Header()
		for k, want := range map[string]string{
			"Content-Security-Policy": CSP,
			"X-Content-Type-Options":  "nosniff",
			"Referrer-Policy":         "no-referrer",
			"X-Frame-Options":         "DENY",
			"Cache-Control":           "no-cache",
		} {
			if got := h.Get(k); got != want {
				t.Errorf("GET %s: %s = %q, want %q", path, k, got, want)
			}
		}
	}
	if ct := serve(t, http.MethodGet, "/ui/app.js").Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("app.js Content-Type = %q", ct)
	}
	if body := serve(t, http.MethodGet, "/ui/").Body.String(); !strings.Contains(body, `src="app.js"`) {
		t.Errorf("/ui/ does not serve index.html: %.200s", body)
	}
}

func TestMountLeavesTheRestToNext(t *testing.T) {
	for _, path := range []string{"/v1/me", "/", "/uix", "/healthz"} {
		rec := serve(t, http.MethodGet, path)
		if rec.Code != http.StatusTeapot || rec.Header().Get("X-Next") != "1" {
			t.Errorf("GET %s did not reach next: %d", path, rec.Code)
		}
		if rec.Header().Get("Content-Security-Policy") != "" {
			t.Errorf("GET %s carries the editor's CSP", path)
		}
	}
}

func TestRefusesWhatIsNotARead(t *testing.T) {
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		rec := serve(t, m, "/ui/app.js")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("%s /ui/app.js = %d (Allow %q), want 405", m, rec.Code, rec.Header().Get("Allow"))
		}
	}
	if rec := serve(t, http.MethodHead, "/ui/app.js"); rec.Code != http.StatusOK {
		t.Errorf("HEAD = %d", rec.Code)
	}
}

func TestRedirectsAndHidesDirectories(t *testing.T) {
	rec := serve(t, http.MethodGet, "/ui")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/ui/" {
		t.Errorf("GET /ui = %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	for _, path := range []string{"/ui/vendor/", "/ui/vendor/flowit/"} {
		if rec := serve(t, http.MethodGet, path); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 (no listing)", path, rec.Code)
		}
	}
	// Without the slash the file server redirects to the directory, which is
	// then a 404: never a listing.
	for _, path := range []string{"/ui/vendor", "/ui/vendor/flowit"} {
		rec := serve(t, http.MethodGet, path)
		if rec.Code == http.StatusOK {
			t.Errorf("GET %s = 200, want a redirect or 404", path)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			ref, _ := url.Parse(loc)
			loc = (&url.URL{Path: path}).ResolveReference(ref).Path
			if rec := serve(t, http.MethodGet, loc); rec.Code != http.StatusNotFound {
				t.Errorf("GET %s -> %s = %d, want 404", path, loc, rec.Code)
			}
		}
	}
	if rec := serve(t, http.MethodGet, "/ui/nope.js"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown file = %d", rec.Code)
	}
}

// The vendored Flowit is the dist of the commit SOURCE names; a file changed
// by hand would no longer match the checksums of that build.
func TestVendoredFlowitMatchesItsIntegrity(t *testing.T) {
	raw, err := fs.ReadFile(Files(), "vendor/flowit/integrity.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != 2 {
		t.Fatalf("integrity.json lists %d files, want flowit.iife.js and flowit.css", len(want))
	}
	for name, sri := range want {
		b, err := fs.ReadFile(Files(), "vendor/flowit/"+name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha512.Sum384(b)
		if got := "sha384-" + base64.StdEncoding.EncodeToString(sum[:]); got != sri {
			t.Errorf("%s: %s, integrity.json says %s", name, got, sri)
		}
	}
	for _, f := range []string{"LICENSE", "SOURCE"} {
		if _, err := fs.Stat(Files(), "vendor/flowit/"+f); err != nil {
			t.Errorf("vendor/flowit/%s: %v", f, err)
		}
	}
}

// The token sits in sessionStorage, so script in the page could read it. The
// editor's own code builds the DOM from text only and evaluates nothing; the
// CSP forbids inline script, this keeps the code from needing it.
func TestEditorCodeBuildsNoHTMLAndEvaluatesNothing(t *testing.T) {
	banned := regexp.MustCompile(`\.innerHTML\b|\.outerHTML\b|insertAdjacentHTML|document\.write|\beval\s*\(|new\s+Function\b|setTimeout\(\s*['"\x60]|setInterval\(\s*['"\x60]` +
		// Script by other doors: an event handler or a URL as an attribute,
		// navigation by assignment, a script element, a dynamic import.
		`|setAttribute\(\s*['"\x60](?:on|href|src|action|formaction)|location(?:\.href)?\s*=[^=]|createElement\(\s*['"\x60]script|\bimport\s*\(`)
	err := fs.WalkDir(Files(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(path, "vendor/") {
			return err
		}
		b, err := fs.ReadFile(Files(), path)
		if err != nil {
			return err
		}
		s := string(b)
		if loc := banned.FindStringIndex(s); loc != nil {
			t.Errorf("%s: %q", path, s[loc[0]:loc[1]])
		}
		if strings.HasSuffix(path, ".html") {
			if regexp.MustCompile(`<script[^>]*>\s*[^<\s]`).MatchString(s) || strings.Contains(s, "<style") || regexp.MustCompile(`\son[a-z]+=`).MatchString(s) || strings.Contains(s, "style=") {
				t.Errorf("%s has inline script, style or handlers", path)
			}
			if regexp.MustCompile(`(?:src|href)="(?:https?:)?//`).MatchString(s) {
				t.Errorf("%s loads from another origin", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
