//go:build !windows

package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
	"github.com/mind-vm/thinking-core/workflow/scenario"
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

// stack is a database, a scripted model and the two binaries, with a tenant
// and a definition already created over the CLI.
type stack struct {
	t        *testing.T
	env      []string
	realBin  string
	countBin string
	counts   string
	llm      *fakellm.Server
	token    string
	tenant   string
	pool     *pgxpool.Pool
	procs    []*proc
}

// testDBURL is the URL of the test's own database. ConnConfig.ConnString is
// the string the pool was opened with, which is the admin database: a
// subprocess given that would share one database with every other test and
// pick up their agents.
func testDBURL(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	u, err := url.Parse(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + pool.Config().ConnConfig.Database
	return u.String()
}

func newStack(t *testing.T, packs string, replies ...string) *stack {
	t.Helper()
	return newStackAllowing(t, packs, "", replies...)
}

// newStackAllowing is newStack with a definition that allowlists the named
// irreversible functions (a JSON list body such as `"notify"`).
func newStackAllowing(t *testing.T, packs, allow string, replies ...string) *stack {
	t.Helper()
	return newStackOn(t, packs, allow, fakellm.New(t, replies...))
}

// newStackOn is newStackAllowing over a model endpoint the caller built, for
// a test whose agents each need a script of their own (fakellm.NewByModel).
func newStackOn(t *testing.T, packs, allow string, srv *fakellm.Server) *stack {
	t.Helper()
	pool := pgtest.New(t)
	st := &stack{t: t, pool: pool, llm: srv, counts: t.TempDir()}
	bins := t.TempDir()
	st.realBin, st.countBin = filepath.Join(bins, "workflow"), filepath.Join(bins, "workflow-counting")
	goBuild(t, st.realBin, ".")
	goBuild(t, st.countBin, "./internal/e2ebin")
	st.env = []string{
		"WORKFLOW_DATABASE_URL=" + testDBURL(t, pool),
		"OPENAI_API_KEY=k", "OPENAI_BASE_URL=" + st.llm.URL, "OPENAI_CHAT_MODEL=m", "OPENAI_MAX_RETRIES=0",
		"E2E_COUNT_DIR=" + st.counts,
	}

	// Administration over the CLI, against the already migrated database.
	if out := st.run("migrate"); !strings.Contains(out, "up to date") {
		t.Fatalf("migrate: %q", out)
	}
	var tenantID string
	for _, l := range strings.Split(st.run("tenant", "create", "--name", "acme"), "\n") {
		if v, ok := strings.CutPrefix(l, "id="); ok {
			tenantID = v
		}
		if v, ok := strings.CutPrefix(l, "token="); ok {
			st.token = v
		}
	}
	if tenantID == "" || st.token == "" {
		t.Fatal("tenant create printed no id and token")
	}
	st.tenant = tenantID
	defFile := filepath.Join(t.TempDir(), "def.json")
	if err := os.WriteFile(defFile, []byte(`{"id":"mailer","model":"m","packs":[`+packs+`],"allow_irreversible":[`+allow+`]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := st.run("definition", "put", "--tenant", tenantID, "--file", defFile); !strings.Contains(out, "version 1") {
		t.Fatalf("definition put: %q", out)
	}
	t.Cleanup(st.dumpOnFailure)
	return st
}

// dumpOnFailure logs what a failed run left behind: River's view of the
// jobs, the committed steps, and what the model was asked.
func (st *stack) dumpOnFailure() {
	t := st.t
	if !t.Failed() {
		return
	}
	ctx := context.Background()
	if rows, err := st.pool.Query(ctx, `SELECT id, kind, state::text, attempt, attempted_at, scheduled_at, coalesce(errors::text,'') FROM river_job ORDER BY id`); err == nil {
		for rows.Next() {
			var id int64
			var kind, state, errs string
			var attempt int
			var at, sched *time.Time
			_ = rows.Scan(&id, &kind, &state, &attempt, &at, &sched, &errs)
			t.Logf("job %d %s %s attempt=%d attempted_at=%v scheduled_at=%v errors=%s", id, kind, state, attempt, at, sched, errs)
		}
		rows.Close()
	}
	if rows, err := st.pool.Query(ctx, `SELECT seq, step_type, left(content, 60), created_at FROM steps ORDER BY seq`); err == nil {
		for rows.Next() {
			var seq int64
			var typ, content string
			var at time.Time
			_ = rows.Scan(&seq, &typ, &content, &at)
			t.Logf("step %d %s %q %v", seq, typ, content, at)
		}
		rows.Close()
	}
	for i, b := range st.llm.Requests() {
		t.Logf("llm request %d: %d bytes", i+1, len(b))
	}
	for i, p := range st.procs {
		p.mu.Lock()
		t.Logf("process %d output:\n%s", i+1, strings.Join(p.lines, "\n"))
		p.mu.Unlock()
	}
}

func (st *stack) run(args ...string) string {
	st.t.Helper()
	cmd := exec.Command(st.realBin, args...)
	cmd.Env = append(os.Environ(), st.env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		st.t.Fatalf("workflow %v: %v\n%s", args, err, stderr.String())
	}
	return stdout.String()
}

// server starts the API-only process and returns its base URL.
func (st *stack) server() string {
	p := start(st.t, st.env, st.realBin, "serve", "--role=server", "--listen", "127.0.0.1:0", "--migrate=false")
	return "http://" + strings.TrimPrefix(p.waitLine("listening on "), "listening on ")
}

// worker starts a counting worker process; extra is added to its environment
// and flags.
func (st *stack) worker(extraEnv []string, flags ...string) *proc {
	p := start(st.t, append(append([]string{}, st.env...), extraEnv...), st.countBin,
		append([]string{"serve", "--role=worker", "--migrate=false"}, flags...)...)
	st.procs = append(st.procs, p)
	p.waitLine("workers started")
	return p
}

func (st *stack) api(base, method, path string, body any, out any) int {
	st.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, base+path, rd)
	req.Header.Set("Authorization", "Bearer "+st.token)
	req.Header.Set("X-Actor", "e2e")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		st.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func (st *stack) waitStatus(base, id, status string, timeout time.Duration) {
	st.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var a struct{ Status string }
		st.api(base, "GET", "/v1/agents/"+id, nil, &a)
		if a.Status == status {
			return
		}
		if time.Now().After(deadline) {
			st.t.Fatalf("agent is %q, waited %s for %q", a.Status, timeout, status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (st *stack) startAgent(base string) string {
	st.t.Helper()
	var ag struct{ ID string }
	if code := st.api(base, "POST", "/v1/agents", map[string]string{"definition": "mailer", "message": "go"}, &ag); code != 201 {
		st.t.Fatalf("create agent = %d", code)
	}
	return ag.ID
}

// events follows the agent's SSE stream and returns a function that waits
// for an event of the given name.
func (st *stack) events(base, id string) func(name string) {
	st.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*wait)
	st.t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/v1/agents/"+id+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+st.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		st.t.Fatalf("stream: %v %v", resp, err)
	}
	st.t.Cleanup(func() { resp.Body.Close() })
	ch := make(chan string, 256)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				ch <- v
			}
		}
	}()
	return func(name string) {
		st.t.Helper()
		timeout := time.After(wait)
		for {
			select {
			case e, ok := <-ch:
				if !ok {
					st.t.Fatalf("stream ended before %q", name)
				}
				if e == name {
					return
				}
			case <-timeout:
				st.t.Fatalf("timed out waiting for the %q event", name)
			}
		}
	}
}

// TestRestartE2E is what the engine is for, with real processes: an agent
// held at an approval survives its worker being killed without warning, and
// the next worker finishes it with no handler run twice and no model asked
// again.
func TestRestartE2E(t *testing.T) {
	st := newStack(t, `"countWrite","countSend"`, fakellm.Script("countWrite(\"a\");\ncountSend(\"x\");\nanswer(\"sent\")"))
	base := st.server()
	worker := st.worker(nil)
	id := st.startAgent(base)
	waitEvent := st.events(base, id)
	waitEvent("approval")

	// The write ran before the suspension and the send has not: now the worker
	// dies, with no chance to say goodbye.
	if w, s := count(t, st.counts, "countWrite"), count(t, st.counts, "countSend"); w != 1 || s != 0 {
		t.Fatalf("before the kill: write ran %d times and send %d, want 1 and 0", w, s)
	}
	if err := worker.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-worker.done
	st.worker(nil)

	var approvals struct{ Approvals []struct{ ID string } }
	if code := st.api(base, "GET", "/v1/approvals?status=pending", nil, &approvals); code != 200 || len(approvals.Approvals) != 1 {
		t.Fatalf("pending approvals = %d %+v", code, approvals)
	}
	if code := st.api(base, "POST", "/v1/approvals/"+approvals.Approvals[0].ID, map[string]bool{"approve": true}, nil); code != 200 {
		t.Fatalf("approve = %d", code)
	}
	waitEvent("response")
	st.waitStatus(base, id, "completed", wait)

	if w, s := count(t, st.counts, "countWrite"), count(t, st.counts, "countSend"); w != 1 || s != 1 {
		t.Errorf("handlers ran write=%d send=%d times, want exactly once each", w, s)
	}
	if n := len(st.llm.Requests()); n != 1 {
		t.Errorf("model received %d requests, want exactly 1", n)
	}
}

// TestCrashMidPhaseE2E kills a worker while a phase is in flight, between a
// call that already took effect and one that never returns. Nothing was
// committed for that phase, so recovery is River rescuing the orphaned job
// after --rescue-after and the next worker re-running the stored script,
// with the finished call answered from the call cache.
func TestCrashMidPhaseE2E(t *testing.T) {
	st := newStack(t, `"countWrite","gate"`, fakellm.Script("countWrite(\"a\");\ngate(\"x\");\nanswer(\"done\")"))
	base := st.server()
	// Short limits so the rescue horizon is seconds, not the default minutes:
	// a job may run 8s, and counts as dead 10s after it started.
	flags := []string{"--phase-window=1s", "--phase-timeout=5s", "--job-timeout=8s", "--rescue-after=10s"}
	worker := st.worker(nil, flags...)
	id := st.startAgent(base)

	// Evidence the phase is mid-call: the write took effect and the gate was entered.
	deadline := time.Now().Add(wait)
	for {
		if _, err := os.Stat(filepath.Join(st.counts, "gate.entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker never reached the gate")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if w := count(t, st.counts, "countWrite"); w != 1 {
		t.Fatalf("before the kill the write ran %d times, want 1", w)
	}
	if err := worker.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-worker.done
	var a struct{ Status string }
	st.api(base, "GET", "/v1/agents/"+id, nil, &a)
	if a.Status != "running" {
		t.Fatalf("after the crash the agent is %q, want running (the phase was never committed)", a.Status)
	}

	// The killed process never got to count the phase out.
	var dead int
	if err := st.pool.QueryRow(context.Background(), `SELECT unfinished_phases FROM agents WHERE id = $1`, id).Scan(&dead); err != nil {
		t.Fatal(err)
	}
	if dead != 1 {
		t.Fatalf("after the kill unfinished_phases = %d, want 1", dead)
	}

	// The second process lets the gate through. The agent must finish on its
	// own, once River's rescuer (every 30s, on the leader) frees the job.
	st.worker([]string{"E2E_GATE_OPEN=1"}, flags...)
	st.waitStatus(base, id, "completed", 100*time.Second)

	// The killed process left its phase counted in; the second one's commit
	// must have cleared it, or one crash would be remembered forever.
	var unfinished int
	if err := st.pool.QueryRow(context.Background(), `SELECT unfinished_phases FROM agents WHERE id = $1`, id).Scan(&unfinished); err != nil {
		t.Fatal(err)
	}
	if unfinished != 0 {
		t.Errorf("unfinished_phases = %d after completion, want 0", unfinished)
	}
	if w := count(t, st.counts, "countWrite"); w != 1 {
		t.Errorf("the write ran %d times across both processes, want exactly once (the replay cache)", w)
	}
	// One request: the model wrote the script in the first process and its
	// think phase was committed; the second process re-ran that stored script
	// and the answer ended the run, so nothing asked the model again.
	if n := len(st.llm.Requests()); n != 1 {
		t.Errorf("model received %d requests, want exactly 1", n)
	}
}

// A worker over its memory limit leaves by itself with status 3, so the
// restart policy and the crash counter see a death they can tell from an
// error. A limit of 1 MB is below what any Go process holds at start.
func TestWorkerExitsWhenOverItsMemoryLimitE2E(t *testing.T) {
	st := newStack(t, ``)
	p := start(t, st.env, st.realBin, "serve", "--role=worker", "--migrate=false", "--memory-limit=1000000")
	select {
	case <-p.done:
	case <-time.After(wait):
		t.Fatal("the worker did not exit above its memory limit")
	}
	if code := p.cmd.ProcessState.ExitCode(); code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
}

// TestCrashAfterEffectE2E is what the outbox exists for. The worker is killed
// while a phase is in flight, after the script has called notify and before
// anything was committed. Without the outbox the mail would already be out,
// and the re-run would send it again; with it nothing was sent by the dead
// worker, and the next one delivers once.
func TestCrashAfterEffectE2E(t *testing.T) {
	st := newStackAllowing(t, `"countWrite","notify","gate"`, `"notify"`,
		fakellm.Script("countWrite(\"a\");\nnotify(\"bob@x\", \"s\", \"t\");\ngate(\"x\");\nanswer(\"done\")"))
	base := st.server()
	flags := []string{"--phase-window=1s", "--phase-timeout=5s", "--job-timeout=8s", "--rescue-after=10s"}
	worker := st.worker(nil, flags...)
	id := st.startAgent(base)

	deadline := time.Now().Add(wait)
	for {
		if _, err := os.Stat(filepath.Join(st.counts, "gate.entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker never reached the gate")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := worker.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-worker.done
	if n := count(t, st.counts, "notify"); n != 0 {
		t.Fatalf("the dead worker delivered %d times, want 0: nothing was committed", n)
	}
	var queued int
	if err := st.pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("outbox rows after the crash = %d (%v), want 0", queued, err)
	}

	st.worker([]string{"E2E_GATE_OPEN=1"}, flags...)
	st.waitStatus(base, id, "completed", 100*time.Second)
	deadline = time.Now().Add(wait)
	for count(t, st.counts, "notify") == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	// Give a duplicate the time it would need to show up.
	time.Sleep(500 * time.Millisecond)

	if n := count(t, st.counts, "notify"); n != 1 {
		t.Errorf("notify was delivered %d times across both workers, want exactly once", n)
	}
	if w := count(t, st.counts, "countWrite"); w != 1 {
		t.Errorf("the write ran %d times, want exactly once (the replay cache)", w)
	}
	var status string
	if err := st.pool.QueryRow(context.Background(), `SELECT status FROM outbox`).Scan(&status); err != nil || status != "delivered" {
		t.Errorf("outbox row = %q (%v), want delivered", status, err)
	}
}

// TestKillVersionE2E stops one version of a workflow through the CLI while a
// worker has its instances asleep, and checks what an operator is promised:
// that version's instances end, the other version's do not, and the killed
// version can start nothing more. --hard goes through the kill listener of the
// real worker process.
func TestKillVersionE2E(t *testing.T) {
	st := newStack(t, "")
	base := st.server()
	st.worker(nil)

	dir := t.TempDir()
	def := filepath.Join(dir, "napper.json")
	if err := os.WriteFile(def, []byte(`{"id":"napper","kind":"workflow","watch_count":2,"code":"sleep(3600000);\nreturn 1;"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for v := 1; v <= 2; v++ {
		if out := st.run("definition", "put", "--tenant", st.tenant, "--file", def); !strings.Contains(out, "version "+string(rune('0'+v))) {
			t.Fatalf("definition put: %q", out)
		}
	}
	startOf := func(version int) (id string, code int) {
		var a struct {
			ID      string
			Watched bool
		}
		code = st.api(base, "POST", "/v1/agents", map[string]any{"definition": "napper", "version": version, "input": 1}, &a)
		return a.ID, code
	}
	v1a, _ := startOf(1)
	v1b, _ := startOf(1)
	v2, _ := startOf(2)
	for _, id := range []string{v1a, v1b, v2} {
		st.waitStatus(base, id, "sleeping", wait)
	}

	out := st.run("kill", "--tenant", st.tenant, "--definition", "napper", "--version", "1", "--hard")
	if !strings.Contains(out, "killed 2 instances") {
		t.Fatalf("kill printed %q, want it to say 2 instances", out)
	}
	st.waitStatus(base, v1a, "killed", wait)
	st.waitStatus(base, v1b, "killed", wait)
	var a struct{ Status string }
	st.api(base, "GET", "/v1/agents/"+v2, nil, &a)
	if a.Status != "sleeping" {
		t.Fatalf("the other version's instance is %q, want sleeping", a.Status)
	}
	if _, code := startOf(1); code != http.StatusConflict {
		t.Fatalf("start on the killed version = %d, want 409", code)
	}
	if _, code := startOf(2); code != http.StatusCreated {
		t.Fatalf("start on the other version = %d, want 201", code)
	}

	if out := st.run("definition", "unwatch", "--tenant", st.tenant, "--definition", "napper", "--version", "2"); !strings.Contains(out, "no longer watched") {
		t.Fatalf("unwatch printed %q", out)
	}
	var d struct {
		WatchEndedAt *string `json:"watch_ended_at"`
		RetiredAt    *string `json:"retired_at"`
	}
	st.api(base, "GET", "/v1/definitions/napper/versions/2", nil, &d)
	if d.WatchEndedAt == nil || d.RetiredAt != nil {
		t.Fatalf("version 2 after unwatch = %+v, want a closed watch and not retired", d)
	}
}

// exampleDir is the lead example, as it ships.
const exampleDir = "../../examples/rechnungsfreigabe"

// rfCase is one run of the example in the engine, described by the scenario
// the simulator runs: the same file says what the model answers, what the
// bank says, what finance decides, and what must come out. If the engine and
// the simulator drift apart, one of them fails this file.
type rfCase struct {
	sc *scenario.Scenario
	// pay is the payment the scenario has arrive, nil when none does.
	pay      *scenario.SignalAnswer
	decision string
}

func loadRF(t *testing.T, name string) rfCase {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(exampleDir, "scenarios", name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse(b)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	c := rfCase{sc: sc}
	for i := range sc.Signals {
		if sc.Signals[i].Name == "zahlungseingang" {
			c.pay = &sc.Signals[i]
		}
	}
	if a, ok := sc.Answers.Approvals["approve:finance"]; ok && len(a.Each) > 0 {
		c.decision = a.Each[0].Decision
	}
	return c
}

// agentReplies is what the model says for each of the scenario's stubbed
// agents: the stub's value, as the answer the agent's output schema asks for.
func (c rfCase) agentReplies(into map[string][]string) {
	for name, a := range c.sc.Agents {
		if a.Returns != nil {
			into[name] = append(into[name], fakellm.Script("answer("+string(a.Returns)+")"))
		}
	}
}

// subset reports whether every key of want is in got with the same value, as
// Expect.Output means it.
func subset(want, got any) bool {
	if w, ok := want.(map[string]any); ok {
		g, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range w {
			if !subset(v, g[k]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(want, got)
}

// TestRechnungsfreigabeE2E runs the lead example with real processes: a
// server and a worker, a Postgres database, a scripted model for the two
// agents, and a person with the role finance who answers the question the
// workflow asks. Each case is a scenario file of the example, so what the
// simulator promised is what the engine is held to.
// wantNodes is the path each case takes through workflow.js, as the diagram's
// node ids, written out by hand (the same paths as the example's own
// positions_test, which holds the simulator to them).
var wantNodes = map[string][]string{
	"ueber_limit_freigegeben": {"/agent:klassifizieren", "prüfung/stage:prüfung", "prüfung/approval:finance",
		"rechnung/stage:rechnung", "rechnung/code:createInvoice", "rechnung/agent:anschreiben", "rechnung/fork:1",
		"versand/stage:versand", "versand/effect:notify", "zahlung/stage:zahlung", "zahlung/wait:signal zahlungseingang"},
	"ueber_limit_abgelehnt": {"/agent:klassifizieren", "prüfung/stage:prüfung", "prüfung/approval:finance"},
	"nicht_bezahlt_erinnerung": {"/agent:klassifizieren", "prüfung/stage:prüfung",
		"rechnung/stage:rechnung", "rechnung/code:createInvoice", "rechnung/agent:anschreiben", "rechnung/fork:1",
		"versand/stage:versand", "versand/effect:notify", "zahlung/stage:zahlung", "zahlung/wait:signal zahlungseingang",
		"zahlung/effect:notify"},
}

// feedNodes reads an instance's "call" events in call order (a call that
// waited has two accounts, the later one stands) and returns the node each
// one locates to, a call's repeats on one line shown once.
func feedNodes(t *testing.T, pool *pgxpool.Pool, id string, g *diagram.Graph) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT payload::text FROM events WHERE agent_id = $1 AND type = 'call' ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type key struct{ seq, index int64 }
	last := map[key][][2]int{}
	var keys []key
	for rows.Next() {
		var raw string
		_ = rows.Scan(&raw)
		var p struct {
			Seq, Index int64
			Name       string
			Sites      [][2]int
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		if p.Name == "wf.correlate" {
			// The instance's key has no node on the diagram.
			continue
		}
		k := key{p.Seq, p.Index}
		if _, ok := last[k]; !ok {
			keys = append(keys, k)
		}
		last[k] = p.Sites
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].seq != keys[j].seq {
			return keys[i].seq < keys[j].seq
		}
		return keys[i].index < keys[j].index
	})
	var out []string
	for _, k := range keys {
		var sites []diagram.Pos
		for _, s := range last[k] {
			sites = append(sites, diagram.Pos{Line: s[0], Col: s[1]})
		}
		n, ok := g.Locate(sites)
		if !ok {
			t.Fatalf("call %v at %v maps to no node", k, last[k])
		}
		if len(out) == 0 || out[len(out)-1] != n {
			out = append(out, n)
		}
	}
	return out
}

func TestRechnungsfreigabeE2E(t *testing.T) {
	cases := []string{"ueber_limit_freigegeben", "ueber_limit_abgelehnt", "nicht_bezahlt_erinnerung"}
	loaded := map[string]rfCase{}
	replies := map[string][]string{}
	for _, n := range cases {
		loaded[n] = loadRF(t, n)
		loaded[n].agentReplies(replies)
	}
	st := newStackOn(t, "", "", fakellm.NewByModel(t, replies))

	// The definitions as the example ships them, but with the model each
	// agent asks for named after the agent, so the scripted endpoint can
	// answer each with its own script.
	dir := t.TempDir()
	for _, n := range []string{"klassifizieren", "anschreiben"} {
		var def map[string]any
		b, err := os.ReadFile(filepath.Join(exampleDir, n+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &def); err != nil {
			t.Fatal(err)
		}
		def["model"] = n
		b, _ = json.Marshal(def)
		f := filepath.Join(dir, n+".json")
		if err := os.WriteFile(f, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if out := st.run("definition", "put", "--tenant", st.tenant, "--file", f); !strings.Contains(out, "version 1") {
			t.Fatalf("definition put %s: %q", n, out)
		}
	}
	for _, n := range []string{"rechnungsfreigabe.json", "workflow.js"} {
		b, err := os.ReadFile(filepath.Join(exampleDir, n))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out := st.run("definition", "put", "--tenant", st.tenant, "--file", filepath.Join(dir, "rechnungsfreigabe.json")); !strings.Contains(out, "version 1") {
		t.Fatalf("definition put workflow: %q", out)
	}
	var fiona string
	for _, l := range strings.Split(st.run("principal", "create", "--tenant", st.tenant, "--name", "fiona", "--roles", "finance"), "\n") {
		if v, ok := strings.CutPrefix(l, "token="); ok {
			fiona = v
		}
	}
	if fiona == "" {
		t.Fatal("principal create printed no token")
	}
	base := st.server()
	st.worker(nil)

	call := func(token, method, path string, body, out any) int {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, base+path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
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

	code, err := os.ReadFile(filepath.Join(exampleDir, "workflow.js"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := diagram.Generate(string(code), diagram.Options{
		Agents:  map[string]diagram.AgentInfo{"klassifizieren": {}, "anschreiben": {}},
		Effects: map[string]bool{"notify": true},
	})
	if err != nil {
		t.Fatal(err)
	}

	// A sender with no worker of its own: the payment arrives from outside the
	// engine's processes, through the same door an API route would use.
	sender, err := workflow.New(workflow.Options{Pool: st.pool, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range cases {
		c := loaded[name]
		t.Run(name, func(t *testing.T) {
			notifyBefore := count(t, st.counts, "notify")
			invoicesBefore := count(t, st.counts, "createInvoice")

			// A short Mahnfrist where nobody pays (the example's default is 30
			// days), a long one where the payment is delivered below: the
			// wait must end by the signal, not by its deadline.
			var input map[string]any
			if err := json.Unmarshal(c.sc.Input, &input); err != nil {
				t.Fatal(err)
			}
			input["mahnfrist"] = 500
			if c.pay != nil {
				input["mahnfrist"] = 10 * 60 * 1000
			}
			var ag struct{ ID string }
			if code := st.api(base, "POST", "/v1/agents", map[string]any{"definition": "rechnungsfreigabe", "input": input}, &ag); code != http.StatusCreated {
				t.Fatalf("start = %d", code)
			}

			var approvals []map[string]any
			if c.decision != "" {
				// The question comes after the classifier ended, so the
				// instance is "waiting" for a while before it is asking.
				var list struct{ Approvals []map[string]any }
				for end := time.Now().Add(wait); len(list.Approvals) == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
					call(fiona, "GET", "/v1/approvals?status=pending", nil, &list)
				}
				if len(list.Approvals) != 1 {
					t.Fatalf("pending approvals = %v, want the one finance question", list.Approvals)
				}
				approvals = list.Approvals
				if code := call(fiona, "POST", "/v1/approvals/"+approvals[0]["id"].(string), map[string]bool{"approve": c.decision == scenario.DecisionApprove}, nil); code != http.StatusOK {
					t.Fatalf("decide = %d", code)
				}
			}
			if c.pay != nil {
				// The payment comes from outside, addressed by the invoice
				// number and not by the instance: the key the script
				// registered with correlate().
				var key string
				for end := time.Now().Add(wait); key == "" && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
					_ = st.pool.QueryRow(context.Background(), `SELECT coalesce(correlation_key, '') FROM agents WHERE id = $1`, ag.ID).Scan(&key)
				}
				if !regexp.MustCompile(`^R-\d{4}$`).MatchString(key) {
					t.Fatalf("correlation key = %q, want the invoice number", key)
				}
				if _, err := sender.Signal(context.Background(), st.tenant, workflow.SignalSpec{
					Definition: "rechnungsfreigabe", Key: "R-9999", Name: c.pay.Name, Payload: c.pay.Payload,
				}); !errors.Is(err, workflow.ErrNotFound) {
					t.Fatalf("a signal to a key nobody holds: %v, want ErrNotFound", err)
				}
				// Sent whether or not the instance has reached the wait yet: a
				// signal that comes first is buffered and taken at the commit
				// that would have left it waiting.
				sent, err := sender.Signal(context.Background(), st.tenant, workflow.SignalSpec{
					Definition: "rechnungsfreigabe", Key: key, Name: c.pay.Name, Payload: c.pay.Payload,
				})
				if err != nil {
					t.Fatalf("signal by key: %v", err)
				}
				if sent.InstanceID != ag.ID {
					t.Fatalf("the signal reached %s, want %s", sent.InstanceID, ag.ID)
				}
			}
			st.waitStatus(base, ag.ID, "completed", wait)

			// What the simulator expects of the same file.
			want := c.sc.Expect
			var got struct{ Output *string }
			st.api(base, "GET", "/v1/agents/"+ag.ID, nil, &got)
			if got.Output == nil {
				t.Fatal("the instance completed with no output")
			}
			var wantOut, gotOut any
			_ = json.Unmarshal(want.Output, &wantOut)
			err := json.Unmarshal([]byte(*got.Output), &gotOut)
			// An invoice number counts on in the host's own books, and the
			// simulator's counts from one in every run: only its shape is
			// comparable.
			if g, ok := gotOut.(map[string]any); ok {
				if n, _ := g["rechnung"].(string); regexp.MustCompile(`^R-\d{4}$`).MatchString(n) {
					g["rechnung"] = "R-0001"
				}
			}
			if err != nil || !subset(wantOut, gotOut) {
				t.Errorf("output = %s, scenario expects %s", *got.Output, want.Output)
			}

			// Unpaid means the wait ended by its deadline, and the log says so.
			var timeouts int
			_ = st.pool.QueryRow(context.Background(), `SELECT count(*) FROM events WHERE agent_id = $1 AND type = 'wait_timeout' AND payload->>'mode' = 'signal'`, ag.ID).Scan(&timeouts)
			if wantTimeouts := map[bool]int{true: 1}[name == "nicht_bezahlt_erinnerung"]; (name == "nicht_bezahlt_erinnerung" || c.pay != nil) && timeouts != wantTimeouts {
				t.Errorf("%d signal wait timeouts, want %d", timeouts, wantTimeouts)
			}

			rows, err := st.pool.Query(context.Background(), `SELECT payload->>'name' FROM events WHERE agent_id = $1 AND type = 'stage' ORDER BY id`, ag.ID)
			if err != nil {
				t.Fatal(err)
			}
			stages := []string{}
			for rows.Next() {
				var s string
				_ = rows.Scan(&s)
				stages = append(stages, s)
			}
			rows.Close()
			if want.Stages != nil && !reflect.DeepEqual(stages, want.Stages) {
				t.Errorf("stages = %v, scenario expects %v", stages, want.Stages)
			}

			// The mails: the scenario's notify effects, no more and no fewer.
			wantMails := 0
			for _, e := range want.Effects {
				if e.Call == "notify" && e.Count != nil {
					wantMails += *e.Count
				}
			}
			deadline := time.Now().Add(wait)
			for count(t, st.counts, "notify")-notifyBefore < wantMails && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			// Settle, then count again: a second delivery of one call must
			// show up as a surplus line.
			time.Sleep(300 * time.Millisecond)
			if n := count(t, st.counts, "notify") - notifyBefore; n != wantMails {
				t.Errorf("%d mails delivered, scenario expects %d", n, wantMails)
			}
			wantInvoices := 0
			if len(want.Never) == 0 {
				wantInvoices = 1
			}
			if n := count(t, st.counts, "createInvoice") - invoicesBefore; n != wantInvoices {
				t.Errorf("%d invoices booked, want %d", n, wantInvoices)
			}

			// The question went to finance, and only to finance.
			if len(want.Approvals) == 1 {
				if len(approvals) != 1 || approvals[0]["role"] != want.Approvals[0].Roles[0] || approvals[0]["func"] != want.Approvals[0].Call {
					t.Errorf("approval = %v, scenario expects %+v", approvals, want.Approvals[0])
				}
			}

			// Every gated call the run made is on the feed with its position, and
			// each position finds its node in the diagram of the same code: the
			// whole chain, from the gate through the engine's commit to Locate.
			if got, want := feedNodes(t, st.pool, ag.ID, g), wantNodes[name]; !reflect.DeepEqual(got, want) {
				t.Errorf("call events locate to %v, want %v", got, want)
			}

			// The agents ran as children of the instance and ended: the
			// classifier always, the cover letter once the invoice was booked.
			var kids struct {
				Agents []struct{ ID, Status, Definition string }
			}
			st.api(base, "GET", "/v1/agents?parent="+ag.ID, nil, &kids)
			wantKids := []string{"klassifizieren"}
			if wantInvoices == 1 {
				wantKids = append(wantKids, "anschreiben")
			}
			if len(kids.Agents) != len(wantKids) {
				t.Errorf("children = %+v, want %v", kids.Agents, wantKids)
			}
			for _, w := range wantKids {
				found := false
				for _, k := range kids.Agents {
					found = found || (k.Definition == w && k.Status == "completed")
				}
				if !found {
					t.Errorf("no completed child %s; children: %+v", w, kids.Agents)
				}
			}
		})
	}
}

// runBin runs one command of a binary against the stack's database and
// returns what it printed.
func (st *stack) runBin(bin string, args ...string) (stdout, stderr string, err error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), st.env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

// TestDiagramCLI drives the real binary on the lead example, offline and
// against the stored version, and holds both to the generator's golden. The
// stock binary knows no host functions, so it draws their calls as plain steps:
// the counting binary has the example's host, as a server with its effects
// must.
func TestDiagramCLI(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	for _, n := range []string{"klassifizieren", "anschreiben", "rechnungsfreigabe"} {
		if out := st.run("definition", "put", "--tenant", st.tenant, "--file", filepath.Join(exampleDir, n+".json")); !strings.Contains(out, "version 1") {
			t.Fatalf("definition put %s: %q", n, out)
		}
	}
	goldenEnv, err := os.ReadFile("../../diagram/testdata/rechnungsfreigabe.envelope.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	goldenMmd, err := os.ReadFile("../../diagram/testdata/rechnungsfreigabe.mmd.golden")
	if err != nil {
		t.Fatal(err)
	}
	// Offline there is no stored version, so the meta says 0; the rest is the golden's.
	var want map[string]json.RawMessage
	if err := json.Unmarshal(goldenEnv, &want); err != nil {
		t.Fatal(err)
	}
	// The golden's agent descriptions are made up for the generator's own
	// options; here they are read from the definitions the example ships.
	var wd any
	_ = json.Unmarshal(want["diagram"], &wd)
	for _, n := range wd.(map[string]any)["nodes"].([]any) {
		node := n.(map[string]any)
		if node["type"] != "agent" {
			continue
		}
		data := node["data"].(map[string]any)
		raw, err := os.ReadFile(filepath.Join(exampleDir, data["agent"].(string)+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var def struct{ Description string }
		_ = json.Unmarshal(raw, &def)
		data["description"] = def.Description
	}
	sameDiagram := func(what, raw string, version bool) {
		t.Helper()
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("%s: %v\n%s", what, err, raw)
		}
		var gm, wm map[string]any
		_ = json.Unmarshal(got["meta"], &gm)
		_ = json.Unmarshal(want["meta"], &wm)
		if !version {
			delete(gm, "version")
			delete(wm, "version")
		}
		var gd any
		_ = json.Unmarshal(got["diagram"], &gd)
		if !reflect.DeepEqual(gm, wm) || !reflect.DeepEqual(gd, wd) {
			t.Errorf("%s differs from the golden:\n%s", what, raw)
		}
	}

	offline, errs, err := st.runBin(st.countBin, "diagram", "--file", filepath.Join(exampleDir, "rechnungsfreigabe.json"), "--definitions", exampleDir)
	if err != nil {
		t.Fatalf("offline: %v\n%s", err, errs)
	}
	sameDiagram("offline flowjson", offline, false)

	stored, errs, err := st.runBin(st.countBin, "diagram", "--tenant", st.tenant, "--definition", "rechnungsfreigabe", "--version", "1")
	if err != nil {
		t.Fatalf("stored: %v\n%s", err, errs)
	}
	sameDiagram("stored flowjson", stored, true)

	for what, args := range map[string][]string{
		"offline mermaid": {"--file", filepath.Join(exampleDir, "rechnungsfreigabe.json"), "--definitions", exampleDir},
		"stored mermaid":  {"--tenant", st.tenant, "--definition", "rechnungsfreigabe"},
	} {
		out, errs, err := st.runBin(st.countBin, append([]string{"diagram", "--format", "mermaid"}, args...)...)
		if err != nil || out != string(goldenMmd) {
			t.Errorf("%s: err %v\n%s\nstderr %s", what, err, out, errs)
		}
	}

	// The Blueprint, offline and stored: the four editable values of the lead
	// example are its fields and klassifizieren's output pins come from its
	// output_schema, in the schema's order.
	for what, args := range map[string][]string{
		"offline blueprint": {"--file", filepath.Join(exampleDir, "rechnungsfreigabe.json"), "--definitions", exampleDir},
		"stored blueprint":  {"--tenant", st.tenant, "--definition", "rechnungsfreigabe", "--version", "1"},
	} {
		out, errs, err := st.runBin(st.countBin, append([]string{"diagram", "--format", "blueprint"}, args...)...)
		if err != nil {
			t.Fatalf("%s: %v\n%s", what, err, errs)
		}
		var bp diagram.BlueprintEnvelope
		if err := json.Unmarshal([]byte(out), &bp); err != nil {
			t.Fatalf("%s: %v\n%s", what, err, out)
		}
		var fields, pins []string
		for _, n := range bp.Blueprint.Nodes {
			for _, f := range n.Data.Fields {
				fields = append(fields, fmt.Sprintf("%s %s=%v", n.ID, f.Pin, f.Initial))
			}
			if n.ID == "/agent:klassifizieren" {
				for _, p := range n.Data.Pins {
					if p.Kind == "source" && strings.HasPrefix(p.ID, "v:") {
						pins = append(pins, p.ID)
					}
				}
			}
		}
		sort.Strings(fields)
		wantFields := []string{"#const:LIMIT v=10000", "#zahlung/wait:signal zahlungseingang#timeout a:1=30d",
			"prüfung/approval:finance a:ttl=2d", "rechnung/fork:1 a:timeout=10m"}
		if bp.Meta.BlueprintVersion != 1 || bp.Meta.Workflow != "rechnungsfreigabe" || !reflect.DeepEqual(fields, wantFields) ||
			strings.Join(pins, ",") != "v:kunde,v:betrag,v:email,v:" {
			t.Errorf("%s: meta %+v fields %q pins %q", what, bp.Meta, fields, pins)
		}
	}
	if _, errs, err := st.runBin(st.countBin, "diagram", "--format", "svg", "--file", filepath.Join(exampleDir, "rechnungsfreigabe.json")); err == nil || !strings.Contains(errs, "flowjson, mermaid or blueprint") {
		t.Errorf("unknown format: %v %s", err, errs)
	}

	// --out writes the file and prints nothing.
	to := filepath.Join(t.TempDir(), "d.mmd")
	if out, errs, err := st.runBin(st.countBin, "diagram", "--format", "mermaid", "--out", to, "--file", filepath.Join(exampleDir, "rechnungsfreigabe.json"), "--definitions", exampleDir); err != nil || out != "" {
		t.Fatalf("--out: %v %q %s", err, out, errs)
	}
	if b, _ := os.ReadFile(to); string(b) != string(goldenMmd) {
		t.Errorf("--out file is not the golden:\n%s", b)
	}

	// An agent is not a workflow; the message says so in both modes.
	if _, errs, err := st.runBin(st.countBin, "diagram", "--tenant", st.tenant, "--definition", "klassifizieren"); err == nil || !strings.Contains(errs, "klassifizieren is an agent, not a workflow") {
		t.Errorf("agent, stored: %v %s", err, errs)
	}
	if _, errs, err := st.runBin(st.countBin, "diagram", "--file", filepath.Join(exampleDir, "klassifizieren.json")); err == nil || !strings.Contains(errs, "klassifizieren is an agent, not a workflow") {
		t.Errorf("agent, offline: %v %s", err, errs)
	}
	if _, errs, err := st.runBin(st.countBin, "diagram"); err == nil || !strings.Contains(errs, "--file") {
		t.Errorf("no mode: %v %s", err, errs)
	}
}

// TestSignalCLI sends signals with the real binary to a workflow instance a
// worker has parked at signal(): by key, by id, and a retry under the same
// idempotency key, which must not send twice.
func TestSignalCLI(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	base := st.server()
	st.worker(nil)
	if code := st.api(base, "PUT", "/v1/definitions/order", map[string]any{"kind": "workflow",
		"code": `const p = signal("paid"); return {amount: p.amount};`}, nil); code != 201 {
		t.Fatalf("PUT = %d", code)
	}
	start := func(key string) string {
		t.Helper()
		var ag struct{ ID string }
		if code := st.api(base, "POST", "/v1/agents", map[string]any{"definition": "order", "input": map[string]any{}, "key": key}, &ag); code != 201 {
			t.Fatalf("start = %d", code)
		}
		st.waitStatus(base, ag.ID, "waiting", wait)
		return ag.ID
	}
	byKey, byID := start("INV-1"), start("INV-2")

	payload := filepath.Join(t.TempDir(), "p.json")
	if err := os.WriteFile(payload, []byte(`{"amount": 42}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out := st.run("signal", "--tenant", st.tenant, "--workflow", "order", "--key", "INV-1", "paid", payload, "--idempotency-key", "k1")
	if !strings.Contains(out, "delivered to "+byKey) {
		t.Fatalf("by key: %q", out)
	}
	st.waitStatus(base, byKey, "completed", wait)
	var done struct{ Output string }
	st.api(base, "GET", "/v1/agents/"+byKey, nil, &done)
	if done.Output != `{"amount":42}` {
		t.Errorf("output = %q", done.Output)
	}
	// The retry is the same signal, even though the instance has ended.
	out = st.run("signal", "--tenant", st.tenant, "--workflow", "order", "--key", "INV-1", "--idempotency-key", "k1", "paid", payload)
	if !strings.Contains(out, "already sent") {
		t.Errorf("retry: %q", out)
	}

	out = st.run("signal", "--tenant", st.tenant, "--instance", byID, "paid", "--idempotency-key", "k2")
	if !strings.Contains(out, "delivered to "+byID) {
		t.Fatalf("by id: %q", out)
	}
	st.waitStatus(base, byID, "completed", wait)

	var list struct {
		Signals []struct {
			SentBy string `json:"sent_by"`
		}
	}
	st.api(base, "GET", "/v1/workflows/instances/"+byKey+"/signals", nil, &list)
	if len(list.Signals) != 1 || list.Signals[0].SentBy != "cli" {
		t.Errorf("signals over the API = %+v", list)
	}

	// What the engine refuses is a non-zero exit with its message.
	live := start("INV-3")
	for what, tc := range map[string]struct {
		args []string
		want string
	}{
		"undeclared": {[]string{"--instance", live, "nope"}, "is not a signal"},
		"ended":      {[]string{"--instance", byID, "paid"}, "the instance is completed"},
		"no key":     {[]string{"--workflow", "order", "--key", "INV-9", "paid"}, "not found"},
		"no address": {[]string{"paid"}, "address the instance"},
		"no name":    {[]string{"--instance", byID}, "usage: workflow signal"},
	} {
		_, errs, err := st.runBin(st.realBin, append([]string{"signal", "--tenant", st.tenant}, tc.args...)...)
		if err == nil || !strings.Contains(errs, tc.want) {
			t.Errorf("%s: err %v, stderr %q, want %q", what, err, errs, tc.want)
		}
	}
	if out, _, err := st.runBin(st.realBin, "help"); err != nil || !strings.Contains(out, "signal --tenant") {
		t.Errorf("help does not list signal: %v %q", err, out)
	}
}

// TestMigrateInstancesCLI moves a waiting instance with the real binary: the
// dry run says what would happen and changes nothing, the real run moves it,
// and the signal that wakes it afterwards finishes it with the new version.
func TestMigrateInstancesCLI(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	base := st.server()
	st.worker(nil)
	put := func(code string) {
		t.Helper()
		if c := st.api(base, "PUT", "/v1/definitions/order", map[string]any{"kind": "workflow", "code": code}, nil); c != 201 {
			t.Fatalf("PUT = %d", c)
		}
	}
	put(`const p = signal("paid"); return {amount: p.amount};`)
	var ag struct{ ID string }
	if c := st.api(base, "POST", "/v1/agents", map[string]any{"definition": "order", "input": map[string]any{}}, &ag); c != 201 {
		t.Fatalf("start = %d", c)
	}
	st.waitStatus(base, ag.ID, "waiting", wait)
	put(`const p = signal("paid"); return {amount: p.amount, v2: true};`)
	put(`const p = signal("refund"); return p;`)

	args := func(more ...string) []string {
		return append([]string{"migrate-instances", "--tenant", st.tenant, "--workflow", "order"}, more...)
	}
	out := st.run(args("--from", "1", "--to", "2", "--dry-run")...)
	if !strings.Contains(out, ag.ID+"  migratable") || !strings.Contains(out, "dry run, nothing was changed") {
		t.Fatalf("dry run: %q", out)
	}
	var cur struct {
		DefinitionVersion int `json:"definition_version"`
	}
	st.api(base, "GET", "/v1/agents/"+ag.ID, nil, &cur)
	if cur.DefinitionVersion != 1 {
		t.Fatalf("the dry run moved the instance to %d", cur.DefinitionVersion)
	}

	out = st.run(args("--from", "1", "--to", "3", "--apply", "--instance", ag.ID)...)
	if !strings.Contains(out, ag.ID+"  divergent") || !strings.Contains(out, "at call #0") || !strings.Contains(out, "line 1") || !strings.Contains(out, "1 divergent") {
		t.Fatalf("divergent: %q", out)
	}

	out = st.run(args("--from", "1", "--to", "2", "--apply", "--instance", ag.ID, "--instance", ag.ID)...)
	if !strings.Contains(out, ag.ID+"  migrated") || !strings.Contains(out, "1 migrated") {
		t.Fatalf("apply: %q", out)
	}
	st.api(base, "GET", "/v1/agents/"+ag.ID, nil, &cur)
	if cur.DefinitionVersion != 2 {
		t.Fatalf("definition_version = %d, want 2", cur.DefinitionVersion)
	}
	st.run("signal", "--tenant", st.tenant, "--instance", ag.ID, "paid", writeJSONFile(t, `{"amount": 7}`))
	st.waitStatus(base, ag.ID, "completed", wait)
	var done struct{ Output string }
	st.api(base, "GET", "/v1/agents/"+ag.ID, nil, &done)
	if done.Output != `{"amount":7,"v2":true}` {
		t.Fatalf("output = %q, want version 2's", done.Output)
	}

	for what, tc := range map[string]struct {
		args []string
		want string
	}{
		"no versions":  {[]string{"migrate-instances", "--tenant", st.tenant, "--workflow", "order"}, "usage: workflow migrate-instances"},
		"same version": {args("--from", "2", "--to", "2", "--dry-run"), "two different versions"},
		"unknown":      {args("--from", "1", "--to", "9", "--dry-run"), "not found"},
		"neither":      {args("--from", "1", "--to", "2"), "usage: workflow migrate-instances"},
		"both":         {args("--from", "1", "--to", "2", "--dry-run", "--apply"), "usage: workflow migrate-instances"},
	} {
		_, errs, err := st.runBin(st.realBin, tc.args...)
		if err == nil || !strings.Contains(errs, tc.want) {
			t.Errorf("%s: err %v, stderr %q, want %q", what, err, errs, tc.want)
		}
	}
	if out, _, err := st.runBin(st.realBin, "help"); err != nil || !strings.Contains(out, "migrate-instances --tenant") {
		t.Errorf("help does not list migrate-instances: %v %q", err, out)
	}
}

func writeJSONFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "p.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestShadowCLI replays a real instance through the real binary: the budget
// is the operator's to set (and a run refuses without it), the report is JSON
// on stdout with one line per run on stderr, and what the run spent is shown.
func TestShadowCLI(t *testing.T) {
	pong := fakellm.Script(`answer("pong")`)
	st := newStackOn(t, "", "", fakellm.New(t, pong, pong))
	base := st.server()
	st.worker(nil)

	dir := t.TempDir()
	defFile := filepath.Join(dir, "d.json")
	if err := os.WriteFile(defFile, []byte(`{"id":"d","model":"m","pricing":{"input_micros_per_mtok":1000000,"output_micros_per_mtok":1000000}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st.run("definition", "put", "--tenant", st.tenant, "--file", defFile)
	var src struct{ ID string }
	if code := st.api(base, "POST", "/v1/agents", map[string]any{"definition": "d", "message": "hello"}, &src); code != 201 {
		t.Fatalf("start = %d", code)
	}
	st.waitStatus(base, src.ID, "completed", wait)

	scn := filepath.Join(dir, "s.yaml")
	if err := os.WriteFile(scn, []byte("name: pong\nagent: d\ninput: placeholder\nshadow: {}\nexpect:\n  status: completed\n  answer: { equals: pong }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"shadow", "--tenant", st.tenant, "--scenario", scn, "--instance", src.ID, "--wait", "30s"}

	// Fail closed: a tenant nobody gave a budget cannot spend on a shadow run.
	if _, errs, err := st.runBin(st.realBin, args...); err == nil || !strings.Contains(errs, "no shadow budget") {
		t.Fatalf("without a budget: err %v, stderr %q", err, errs)
	}
	if out := st.run("tenant", "shadow-budget", "--tenant", st.tenant, "--micros", "1000000"); !strings.Contains(out, "1000000") {
		t.Fatalf("shadow-budget: %q", out)
	}

	// A report already there with a loose mode ends up private: it is production data.
	if err := os.WriteFile(filepath.Join(dir, "r.json"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errs, err := st.runBin(st.realBin, append(args, "--out", filepath.Join(dir, "r.json"))...)
	if err != nil {
		t.Fatalf("shadow: %v\n%s", err, errs)
	}
	if !strings.Contains(errs, "pong run 1: pass completed") || !strings.Contains(errs, src.ID) {
		t.Errorf("stderr = %q: one line per run, naming the replayed instance", errs)
	}
	if !strings.Contains(errs, "diff: status completed (same)") {
		t.Errorf("stderr = %q: the diff against the real instance is printed", errs)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("--out given, stdout = %q", out)
	}
	if fi, err := os.Stat(filepath.Join(dir, "r.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("--out mode = %v (%v), want 0600", fi.Mode().Perm(), err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "r.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Runs []struct {
			Status string
			Answer string
			Source *struct {
				InstanceID string `json:"instance_id"`
			}
		}
	}
	if err := json.Unmarshal(raw, &rep); err != nil || len(rep.Runs) != 1 || rep.Runs[0].Answer != "pong" ||
		rep.Runs[0].Source == nil || rep.Runs[0].Source.InstanceID != src.ID {
		t.Fatalf("report = %v %s", err, raw)
	}

	// It is a shadow run in the tenant's list, and `shadow` takes a window.
	var list struct {
		ShadowRuns []struct{ ID string } `json:"shadow_runs"`
	}
	if code := st.api(base, "GET", "/v1/shadow-runs", nil, &list); code != 200 || len(list.ShadowRuns) != 1 {
		t.Errorf("list = %d %+v", code, list)
	}

	for what, tc := range map[string]struct {
		args []string
		want string
	}{
		"no scenario": {[]string{"shadow", "--tenant", st.tenant}, "usage: workflow shadow"},
		"no tenant":   {[]string{"shadow", "--scenario", scn}, "usage: workflow shadow"},
		"both forms":  {append(args, "--since", "24h"), "instances or a window"},
		"limit alone": {[]string{"shadow", "--tenant", st.tenant, "--scenario", scn, "--limit", "3"}, "--limit needs --since"},
		"bad since":   {[]string{"shadow", "--tenant", st.tenant, "--scenario", scn, "--since", "yesterday"}, "--since"},
		"budget both": {[]string{"tenant", "shadow-budget", "--tenant", st.tenant, "--micros", "5", "--clear"}, "usage: workflow tenant shadow-budget"},
		"budget none": {[]string{"tenant", "shadow-budget", "--tenant", st.tenant}, "usage: workflow tenant shadow-budget"},
	} {
		if _, errs, err := st.runBin(st.realBin, tc.args...); err == nil || !strings.Contains(errs, tc.want) {
			t.Errorf("%s: err %v, stderr %q, want %q", what, err, errs, tc.want)
		}
	}
	// A definition naming a host pack: the binary that has the pack starts the
	// run, the stock one refuses it as the API's engine would not.
	wdef := filepath.Join(dir, "w.json")
	if err := os.WriteFile(wdef, []byte(`{"id":"w","model":"m","packs":["countWrite"],"pricing":{"input_micros_per_mtok":1000000,"output_micros_per_mtok":1000000}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st.run("definition", "put", "--tenant", st.tenant, "--file", wdef)
	wscn := filepath.Join(dir, "w.yaml")
	if err := os.WriteFile(wscn, []byte("name: w\nagent: w\ninput: x\nshadow: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errs, err := st.runBin(st.realBin, "shadow", "--tenant", st.tenant, "--scenario", wscn, "--wait", "1s"); err == nil || !strings.Contains(errs, "countWrite") {
		t.Errorf("stock binary with a host pack: err %v, stderr %q, want the pack refused", err, errs)
	}
	if _, errs, err := st.runBin(st.countBin, "shadow", "--tenant", st.tenant, "--scenario", wscn, "--wait", "1s"); strings.Contains(errs, "countWrite") && strings.Contains(errs, "unknown") {
		t.Errorf("host binary refused its own pack: %v %q", err, errs)
	}

	if out := st.run("tenant", "shadow-budget", "--tenant", st.tenant, "--clear"); !strings.Contains(out, "cleared") {
		t.Errorf("--clear: %q", out)
	}
	if _, errs, err := st.runBin(st.realBin, args...); err == nil || !strings.Contains(errs, "no shadow budget") {
		t.Errorf("after --clear: err %v, stderr %q", err, errs)
	}
	if out, _, err := st.runBin(st.realBin, "help"); err != nil || !strings.Contains(out, "shadow --tenant") {
		t.Errorf("help does not list shadow: %v", err)
	}
}

// TestReplayCLI replays an ended workflow instance through the real binary,
// with no model: unchanged code follows the record, a draft that calls the same
// function with other arguments leaves it, and the report is private. The
// binary that knows the host's pack replays it; the stock one refuses it, as
// the API's engine would not.
func TestReplayCLI(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	base := st.server()
	worker := st.worker(nil)

	code := `const r = countWrite("a"); return {r};`
	def := map[string]any{"kind": "workflow", "code": code, "packs": []string{"countWrite"}}
	if c := st.api(base, "PUT", "/v1/definitions/wf", def, nil); c != 201 {
		t.Fatalf("PUT = %d", c)
	}
	var src struct{ ID string }
	if c := st.api(base, "POST", "/v1/agents", map[string]any{"definition": "wf", "input": map[string]any{}}, &src); c != 201 {
		t.Fatalf("start = %d", c)
	}
	st.waitStatus(base, src.ID, "completed", wait)
	writes := count(t, st.counts, "countWrite")

	dir := t.TempDir()
	scn := filepath.Join(dir, "r.yaml")
	if err := os.WriteFile(scn, []byte("name: rp\nworkflow: wf\nreplay: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"replay", "--tenant", st.tenant, "--scenario", scn, "--instance", src.ID, "--wait", "30s"}

	// A report already there with a loose mode ends up private: it is production data.
	rep := filepath.Join(dir, "rep.json")
	if err := os.WriteFile(rep, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errs, err := st.runBin(st.countBin, append(args, "--out", rep)...)
	if err != nil || exitCode(err) != 0 {
		t.Fatalf("replay: %v\n%s", err, errs)
	}
	if !strings.Contains(errs, "rp run 1: pass completed") || !strings.Contains(errs, src.ID) ||
		!strings.Contains(errs, "replay: matches the record (1 calls)") || !strings.Contains(errs, "diff: status completed (same)") {
		t.Errorf("stderr = %q: the run line, the instance, where it stands against the record and the diff", errs)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("--out given, stdout = %q", out)
	}
	if fi, err := os.Stat(rep); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("--out mode = %v (%v), want 0600", fi.Mode().Perm(), err)
	}
	raw, err := os.ReadFile(rep)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Runs []struct {
			Source *struct {
				InstanceID string `json:"instance_id"`
			}
			Replay *struct{ Recorded, Answered int }
		}
	}
	if err := json.Unmarshal(raw, &report); err != nil || len(report.Runs) != 1 || report.Runs[0].Source == nil ||
		report.Runs[0].Source.InstanceID != src.ID || report.Runs[0].Replay == nil || report.Runs[0].Replay.Answered != 1 {
		t.Fatalf("report = %v %s", err, raw)
	}
	if n := count(t, st.counts, "countWrite"); n != writes {
		t.Errorf("the replay called the pack %d times", n-writes)
	}

	// --export writes each run as a scenario file: the directory is private, the
	// file is the instance's record and what it did, and a second export of the
	// same instance overwrites it.
	cases := filepath.Join(dir, "cases")
	for i := 0; i < 2; i++ {
		if _, errs, err := st.runBin(st.countBin, append(args, "--export", cases)...); err != nil || !strings.Contains(errs, "case written: ") {
			t.Fatalf("export %d: %v\n%s", i, err, errs)
		}
	}
	if fi, err := os.Stat(cases); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("--export dir mode = %v (%v), want 0700", fi.Mode().Perm(), err)
	}
	files, err := os.ReadDir(cases)
	if err != nil || len(files) != 1 || files[0].Name() != "case-"+src.ID+".yaml" {
		t.Fatalf("export dir = %v (%v), want one file named for the instance", files, err)
	}
	cf := filepath.Join(cases, files[0].Name())
	if fi, err := os.Stat(cf); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("case file mode = %v (%v), want 0600", fi.Mode().Perm(), err)
	}
	if raw, err := os.ReadFile(cf); err != nil {
		t.Fatal(err)
	} else if sc, err := scenario.Parse(raw); err != nil || sc.Validate() != nil || !strings.Contains(string(raw), "production data") ||
		len(sc.Functions["countWrite"].Sequence) != 1 {
		t.Errorf("case file = %v %v\n%s", err, sc, raw)
	}

	// --workflow names it without a file; a window finds the instance.
	if _, errs, err := st.runBin(st.countBin, "replay", "--tenant", st.tenant, "--workflow", "wf@1", "--since", "1h", "--wait", "30s"); err != nil ||
		!strings.Contains(errs, "matches the record") {
		t.Errorf("--workflow with a window: %v\n%s", err, errs)
	}

	// A draft that asks for something else leaves the record, and the exit says so.
	v2 := filepath.Join(dir, "v2.json")
	b, _ := json.Marshal(map[string]any{"id": "wf", "kind": "workflow", "code": `const r = countWrite("b"); return {r};`, "packs": []string{"countWrite"}})
	if err := os.WriteFile(v2, b, 0o644); err != nil {
		t.Fatal(err)
	}
	_, errs, err = st.runBin(st.countBin, append(args, "--definition", v2)...)
	if exitCode(err) != 1 || !strings.Contains(errs, "replay: leaves the record at call 0 (was countWrite with other arguments, now countWrite)") {
		t.Errorf("draft: err %v, stderr %q", err, errs)
	}

	var list struct {
		Replays []struct{ ID string } `json:"replays"`
	}
	if c := st.api(base, "GET", "/v1/replays", nil, &list); c != 200 || len(list.Replays) != 5 { // report, two exports, window, draft
		t.Errorf("list = %d %+v", c, list)
	}
	var shadows struct {
		ShadowRuns []struct{ ID string } `json:"shadow_runs"`
	}
	if c := st.api(base, "GET", "/v1/shadow-runs", nil, &shadows); c != 200 || len(shadows.ShadowRuns) != 0 {
		t.Errorf("a replay in the shadow list: %d %+v", c, shadows)
	}

	for what, tc := range map[string]struct {
		args []string
		want string
		code int
	}{
		"no source":   {[]string{"replay", "--tenant", st.tenant, "--workflow", "wf"}, "a replay needs ended instances", 3},
		"no workflow": {[]string{"replay", "--tenant", st.tenant}, "usage: workflow replay", 2},
		"both":        {[]string{"replay", "--tenant", st.tenant, "--workflow", "wf", "--scenario", scn}, "usage: workflow replay", 2},
		"limit alone": {[]string{"replay", "--tenant", st.tenant, "--workflow", "wf", "--limit", "3"}, "--limit needs --since", 2},
		"both forms":  {append(append([]string{}, args...), "--since", "24h"), "instances or a window", 2},
		"bad since":   {[]string{"replay", "--tenant", st.tenant, "--workflow", "wf", "--since", "yesterday"}, "--since", 2},
	} {
		if _, errs, err := st.runBin(st.countBin, tc.args...); exitCode(err) != tc.code || !strings.Contains(errs, tc.want) {
			t.Errorf("%s: err %v, stderr %q, want exit %d and %q", what, err, errs, tc.code, tc.want)
		}
	}
	if _, errs, err := st.runBin(st.realBin, args...); exitCode(err) != 3 || !strings.Contains(errs, "countWrite") {
		t.Errorf("stock binary with a host pack: err %v, stderr %q, want the pack refused", err, errs)
	}
	if out, _, err := st.runBin(st.realBin, "help"); err != nil || !strings.Contains(out, "replay --tenant") {
		t.Errorf("help does not list replay: %v", err)
	}

	// With no worker the runs never finish: --wait runs out, exit 3, and the
	// replay stays queued. The worker is the one this test started.
	_ = worker.cmd.Process.Signal(os.Interrupt)
	<-worker.done
	_, errs, err = st.runBin(st.countBin, "replay", "--tenant", st.tenant, "--workflow", "wf", "--instance", src.ID, "--wait", "1s")
	if exitCode(err) != 3 || !strings.Contains(errs, "it goes on") {
		t.Errorf("no worker: err %v, stderr %q, want exit 3 and the replay going on", err, errs)
	}
}

// exitCode is the status a finished command ended with: 0 for no error.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}
