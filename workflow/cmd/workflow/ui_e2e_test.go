//go:build !windows

package main_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/ui"
)

// TestServeUI runs `serve --ui` as a binary: the editor is there with its
// CSP and without a token, the API beside it still wants one. Without the flag
// /ui/ is not served, and a worker refuses the flag.
func TestServeUI(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	get := func(base, path string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}

	off := start(t, st.env, st.realBin, "serve", "--role=server", "--listen", "127.0.0.1:0", "--migrate=false")
	offBase := "http://" + strings.TrimPrefix(off.waitLine("listening on "), "listening on ")
	if res := get(offBase, "/ui/"); res.StatusCode == http.StatusOK {
		t.Errorf("/ui/ without --ui: %d", res.StatusCode)
	}

	bad := exec.Command(st.realBin, "serve", "--role=worker", "--ui", "--migrate=false")
	bad.Env = append(os.Environ(), st.env...)
	if out, err := bad.CombinedOutput(); err == nil || !strings.Contains(string(out), "--ui mounts on the API listener") {
		t.Errorf("worker with --ui: %v\n%s", err, out)
	}

	p := start(t, append(st.env, "WORKFLOW_UI=1"), st.realBin, "serve", "--role=server", "--listen", "127.0.0.1:0", "--migrate=false")
	base := "http://" + strings.TrimPrefix(p.waitLine("listening on "), "listening on ")
	for _, path := range []string{"/ui/", "/ui/app.js", "/ui/vendor/flowit/flowit.iife.js"} {
		res := get(base, path)
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Security-Policy") != ui.CSP {
			t.Errorf("GET %s = %d, CSP %q", path, res.StatusCode, res.Header.Get("Content-Security-Policy"))
		}
	}
	if res := get(base, "/v1/me"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("/v1/me without a token beside the editor = %d, want 401", res.StatusCode)
	}
}
