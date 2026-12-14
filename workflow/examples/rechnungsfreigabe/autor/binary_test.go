//go:build !windows

package autor_test

import (
	"bufio"
	"bytes"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
)

// TestAutorenlauf_Binary drives the built example binary (`serve`, `case`,
// `proposal`) against the scripted endpoint: the same walk as the test above,
// with a real process, the CLI for the person's steps and no in-process
// engine. Run with -v to read the log it writes.
func TestAutorenlauf_Binary(t *testing.T) {
	pool := pgtest.New(t)
	u, err := url.Parse(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + pool.Config().ConnConfig.Database
	srv := fakellm.NewByModel(t, replies(t, closesTheGap(t)))

	bin := filepath.Join(t.TempDir(), "rechnungsfreigabe")
	if out, err := exec.Command("go", "build", "-o", bin, "../cmd/rechnungsfreigabe").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	env := append(os.Environ(), "WORKFLOW_DATABASE_URL="+u.String(), "OPENAI_API_KEY=k", "OPENAI_BASE_URL="+srv.URL, "OPENAI_CHAT_MODEL=m", "OPENAI_MAX_RETRIES=0")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, se.String())
		}
		return so.String()
	}
	field := func(out, key string) string {
		for _, l := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(l, key+"="); ok {
				return v
			}
		}
		t.Fatalf("no %s in %q", key, out)
		return ""
	}

	tout := run("tenant", "create", "--name", "acme")
	tenant, admin := field(tout, "id"), field(tout, "token")
	paula := field(run("principal", "create", "--tenant", tenant, "--name", "paula", "--roles", "publisher"), "token")

	// The process and its log: stopped by the pid this test started.
	cmd := exec.Command(bin, "serve", "--role=all", "--listen", "127.0.0.1:0", "--migrate=false")
	cmd.Env = env
	pipe, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lines []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pipe)
		for sc.Scan() {
			mu.Lock()
			lines = append(lines, sc.Text())
			mu.Unlock()
		}
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	var base string
	eventually(t, "the server to listen", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, l := range lines {
			if i := strings.Index(l, "listening on "); i >= 0 {
				base = "http://" + strings.TrimSpace(l[i+len("listening on "):])
			}
		}
		return base != ""
	})
	d := &demo{t: t, url: base, tenant: tenant, admin: admin, tokens: map[string]string{"paula": paula}, pool: pool}

	say := func(format string, a ...any) { t.Logf("== "+format, a...) }
	for _, def := range definitions(t) {
		id := def["id"].(string)
		delete(def, "id")
		if code := d.call(admin, "PUT", "/v1/definitions/"+id, def, nil); code != http.StatusCreated {
			t.Fatalf("PUT %s = %d", id, code)
		}
	}
	say("definitions published: klassifizieren, anschreiben, rechnungsfreigabe@1, autor, szenarien, autorenlauf")
	inst := d.start()
	say("autorenlauf started: %s", inst)

	c := d.openCase()
	say("case %s opened, status %s", c.ID, c.Status)
	t.Logf("$ workflow case show --case %s\n%s", c.ID, trim(run("case", "show", "--tenant", tenant, "--case", c.ID), 14))
	t.Logf("$ workflow case confirm --case %s --hash %.12s...\n%s", c.ID, c.CriteriaHash, trim(run("case", "confirm", "--tenant", tenant, "--case", c.ID, "--hash", c.CriteriaHash), 6))

	r1 := d.proposal(1)
	t.Logf("$ workflow proposal show (revision 1)\n%s", trim(run("proposal", "show", "--tenant", tenant, "--proposal", r1.Proposal.ID, "--text"), 40))
	r2 := d.proposal(2)
	text := run("proposal", "show", "--tenant", tenant, "--proposal", r2.Proposal.ID, "--text")
	t.Logf("$ workflow proposal show (revision 2)\n%s", trim(text, 60))
	if r1.Proposal.Status != "blocked" || r2.Proposal.Status != "ready" || !strings.Contains(text, "READY") {
		t.Fatalf("revision 1 %s, revision 2 %s", r1.Proposal.Status, r2.Proposal.Status)
	}
	pub := run("proposal", "publish", "--tenant", tenant, "--proposal", r2.Proposal.ID)
	t.Logf("$ workflow proposal publish\n%s", trim(pub, 8))
	if !strings.Contains(pub, `"published_version": 2`) {
		t.Fatalf("publish: %s", pub)
	}
	eventually(t, "the authoring instance to complete", func() bool { s, _ := d.instance(inst); return s == "completed" })
	_, out := d.instance(inst)
	say("autorenlauf returned %v", out)
}

func trim(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = append(l[:n], "...")
	}
	return strings.Join(l, "\n")
}
