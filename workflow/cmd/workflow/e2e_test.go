//go:build !windows

package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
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

const wait = 30 * time.Second

// proc is a subprocess whose output lines can be waited on.
type proc struct {
	t     *testing.T
	cmd   *exec.Cmd
	mu    sync.Mutex
	lines []string
	done  chan struct{}
}

func start(t *testing.T, env []string, bin string, args ...string) *proc {
	t.Helper()
	p := &proc{t: t, done: make(chan struct{})}
	p.cmd = exec.Command(bin, args...)
	p.cmd.Env = append(os.Environ(), env...)
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p.cmd.Stderr = p.cmd.Stdout
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.done)
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			p.mu.Lock()
			p.lines = append(p.lines, sc.Text())
			p.mu.Unlock()
		}
		_ = p.cmd.Wait()
	}()
	// The process is stopped by its pid, which this test started: SIGTERM
	// first, then the hard way if it ignores it.
	t.Cleanup(func() {
		_ = p.cmd.Process.Signal(os.Interrupt)
		select {
		case <-p.done:
		case <-time.After(15 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

// waitLine blocks until an output line contains substr and returns it.
func (p *proc) waitLine(substr string) string {
	p.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		p.mu.Lock()
		for _, l := range p.lines {
			if strings.Contains(l, substr) {
				p.mu.Unlock()
				return l
			}
		}
		out := strings.Join(p.lines, "\n")
		p.mu.Unlock()
		select {
		case <-p.done:
			p.t.Fatalf("process exited while waiting for %q; output:\n%s", substr, out)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("timed out waiting for output %q; output:\n%s", substr, out)
		}
	}
}

func goBuild(t *testing.T, out, pkg string) {
	t.Helper()
	b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput()
	if err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, b)
	}
}

func count(t *testing.T, dir, name string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name+".log"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(b)))
}

// TestRestartE2E is what the engine is for, with real processes: an agent
// held at an approval survives its worker being killed without warning, and
// the next worker finishes it with no handler run twice and no model asked
// again.
func TestRestartE2E(t *testing.T) {
	pool := pgtest.New(t)
	dbURL := pool.Config().ConnConfig.ConnString()
	llm := fakellm.New(t, fakellm.Script("countWrite(\"a\");\ncountSend(\"x\");\nanswer(\"sent\")"))

	bins := t.TempDir()
	realBin, countBin := filepath.Join(bins, "workflow"), filepath.Join(bins, "workflow-counting")
	goBuild(t, realBin, ".")
	goBuild(t, countBin, "./internal/e2ebin")

	counts := t.TempDir()
	env := []string{
		"WORKFLOW_DATABASE_URL=" + dbURL,
		"OPENAI_API_KEY=k", "OPENAI_BASE_URL=" + llm.URL, "OPENAI_CHAT_MODEL=m", "OPENAI_MAX_RETRIES=0",
		"E2E_COUNT_DIR=" + counts,
	}
	run := func(bin string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), env...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s %v: %v\n%s", filepath.Base(bin), args, err, stderr.String())
		}
		return stdout.String()
	}

	// Administration over the CLI, against the already migrated database.
	if out := run(realBin, "migrate"); !strings.Contains(out, "up to date") {
		t.Fatalf("migrate: %q", out)
	}
	var tenantID, token string
	for _, l := range strings.Split(run(realBin, "tenant", "create", "--name", "acme"), "\n") {
		if v, ok := strings.CutPrefix(l, "id="); ok {
			tenantID = v
		}
		if v, ok := strings.CutPrefix(l, "token="); ok {
			token = v
		}
	}
	if tenantID == "" || token == "" {
		t.Fatal("tenant create printed no id and token")
	}
	defFile := filepath.Join(t.TempDir(), "def.json")
	if err := os.WriteFile(defFile, []byte(`{"id":"mailer","model":"m","packs":["countWrite","countSend"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := run(realBin, "definition", "put", "--tenant", tenantID, "--file", defFile); !strings.Contains(out, "version 1") {
		t.Fatalf("definition put: %q", out)
	}

	server := start(t, env, realBin, "serve", "--role=server", "--listen", "127.0.0.1:0", "--migrate=false")
	base := "http://" + strings.TrimPrefix(server.waitLine("listening on "), "listening on ")
	worker := start(t, env, countBin, "serve", "--role=worker", "--migrate=false")
	worker.waitLine("workers started")

	api := func(method, path string, body any, out any) int {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, base+path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Actor", "e2e")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}
	var ag struct{ ID string }
	if code := api("POST", "/v1/agents", map[string]string{"definition": "mailer", "message": "go"}, &ag); code != 201 {
		t.Fatalf("create agent = %d", code)
	}

	// Watch over SSE, as a client would, and wait for the suspend.
	ctx, cancel := context.WithTimeout(context.Background(), 2*wait)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/v1/agents/"+ag.ID+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %v", resp, err)
	}
	defer resp.Body.Close()
	events := make(chan string, 256)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				events <- v
			}
		}
	}()
	waitEvent := func(name string) {
		t.Helper()
		timeout := time.After(wait)
		for {
			select {
			case e, ok := <-events:
				if !ok {
					t.Fatalf("stream ended before %q", name)
				}
				if e == name {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for the %q event", name)
			}
		}
	}
	waitEvent("approval")

	// The write ran before the suspension and the send has not: now the worker
	// dies, with no chance to say goodbye.
	if w, s := count(t, counts, "countWrite"), count(t, counts, "countSend"); w != 1 || s != 0 {
		t.Fatalf("before the kill: write ran %d times and send %d, want 1 and 0", w, s)
	}
	if err := worker.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-worker.done

	worker2 := start(t, env, countBin, "serve", "--role=worker", "--migrate=false")
	worker2.waitLine("workers started")

	var approvals struct{ Approvals []struct{ ID string } }
	if code := api("GET", "/v1/approvals?status=pending", nil, &approvals); code != 200 || len(approvals.Approvals) != 1 {
		t.Fatalf("pending approvals = %d %+v", code, approvals)
	}
	if code := api("POST", "/v1/approvals/"+approvals.Approvals[0].ID, map[string]bool{"approve": true}, nil); code != 200 {
		t.Fatalf("approve = %d", code)
	}
	waitEvent("response")

	deadline := time.Now().Add(wait)
	for {
		var a struct{ Status string }
		api("GET", "/v1/agents/"+ag.ID, nil, &a)
		if a.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent is %q, want completed", a.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if w, s := count(t, counts, "countWrite"), count(t, counts, "countSend"); w != 1 || s != 1 {
		t.Errorf("handlers ran write=%d send=%d times, want exactly once each", w, s)
	}
	if n := len(llm.Requests()); n != 1 {
		t.Errorf("model received %d requests, want exactly 1", n)
	}
}
