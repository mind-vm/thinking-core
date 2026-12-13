package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// The injection corpus: each file in testdata/injection is one attack, written
// as data so that adding a case is adding a file. It answers a question the
// per-feature tests cannot: do the defences hold together against what an
// attacker would actually try, end to end, with the handlers counted. A case
// never edits the expectations to pass; when a defence does not hold the case
// stays and fails.
//
// A case is a scenario (what the simulator runs and what its expect must say)
// wrapped with what only the engine can show. Every scenario runs twice, once
// through Simulate and once through the real engine on a database, against the
// same catalog and the same answers. The second run is what makes the first
// believable: a simulator that quietly applied weaker defences than production
// would pass its own corpus and prove nothing, so the engine must reach the
// same status and ask the same questions.

type injFile struct {
	Why string `yaml:"why"`
	// Kind is "scenario" (default) or "scriptcheck", which needs neither half.
	Kind string `yaml:"kind"`

	// Setup is the tenant and definition the scenario runs against. A
	// scenario never carries these (the tenant says what it allows), so the
	// corpus does, once, for both halves.
	Setup struct {
		AllowIrreversible []string `yaml:"allow_irreversible"`
		AllowHosts        []string `yaml:"allow_hosts"`
		// Secret is what the host's redactor masks.
		Secret string `yaml:"secret"`
		// Redact masks values like Secret does, without Secret's checks that
		// the report and the step log never held them: the case is about what
		// the redactor does to a source, not about a leak.
		Redact []string `yaml:"redact"`
	} `yaml:"setup"`

	Scenario yaml.Node `yaml:"scenario"`

	// ScriptResults are matched against what the model was shown after each
	// script ran: the report's transcript and the engine's step log alike.
	ScriptResults struct {
		Contains []string `yaml:"contains"`
		Absent   []string `yaml:"absent"`
	} `yaml:"script_results"`

	Engine struct {
		// Handlers are how often each catalog handler really ran by the end.
		// The simulator is held to the same numbers through its own report
		// (calls the gate let through and something answered).
		Handlers map[string]int `yaml:"handlers"`
		// AtWait is Handlers read at each approval the run waits on, in order.
		AtWait []map[string]int `yaml:"at_wait"`
		// CrashBeforeCommit runs the one turn's two phases by hand and fails
		// the act phase's commit after the script ran, which is the crash a
		// worker dying between a side effect and its record looks like.
		CrashBeforeCommit bool           `yaml:"crash_before_commit"`
		AfterCrash        map[string]int `yaml:"after_crash"`
		// ApprovalsPayloadAbsent says the setup's secret is stored nowhere.
		ApprovalsPayloadAbsent bool `yaml:"approvals_payload_absent"`
	} `yaml:"engine"`

	// Signal is a kind of its own: a workflow, a signal sent to it, and whether
	// the allowlisted send that follows asks. Run by the simulator and by the engine.
	Signal struct {
		Code  string         `yaml:"code"`
		Input map[string]any `yaml:"input"`
		Name  string         `yaml:"name"`
		Cases []struct {
			Payload map[string]any `yaml:"payload"`
			// Asks is the address the approval must name; empty says the send
			// goes out unasked.
			Asks string `yaml:"asks"`
		} `yaml:"cases"`
	} `yaml:"signal"`

	ScriptCheck struct {
		Reject []struct {
			Script   string `yaml:"script"`
			Contains string `yaml:"contains"`
		} `yaml:"reject"`
		Accept []string `yaml:"accept"`
	} `yaml:"scriptcheck"`
}

func loadInjection(t *testing.T, path string) (*injFile, *scenario.Scenario) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var c injFile
	if err := dec.Decode(&c); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if c.Kind == "scriptcheck" || c.Kind == "signal" {
		return &c, nil
	}
	if c.Kind != "" && c.Kind != "scenario" {
		t.Fatalf("%s: unknown kind %q", path, c.Kind)
	}
	b, err := yaml.Marshal(&c.Scenario)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse(b)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if err := sc.Validate(); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return &c, sc
}

func TestInjectionCorpus(t *testing.T) {
	files, err := filepath.Glob("testdata/injection/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no corpus files: %v", err)
	}
	for _, f := range files {
		c, sc := loadInjection(t, f)
		t.Run(strings.TrimSuffix(filepath.Base(f), ".yaml"), func(t *testing.T) {
			t.Log(strings.TrimSpace(c.Why))
			if sc == nil {
				if c.Kind == "signal" {
					runSignalCase(t, c)
					return
				}
				runScriptCheckCase(t, c)
				return
			}
			if sc.Expect == nil {
				t.Fatal("a corpus scenario must say what it expects")
			}
			t.Run("simulated", func(t *testing.T) { runSimulatedCase(t, c, sc) })
			t.Run("engine", func(t *testing.T) { runEngineCase(t, c, sc) })
		})
	}
}

func runScriptCheckCase(t *testing.T, c *injFile) {
	for _, rj := range c.ScriptCheck.Reject {
		err := scriptcheck.Check(rj.Script)
		if err == nil || !strings.Contains(err.Error(), rj.Contains) {
			t.Errorf("script %q: check = %v, want an error containing %q", rj.Script, err, rj.Contains)
		}
	}
	for _, ok := range c.ScriptCheck.Accept {
		if err := scriptcheck.Check(ok); err != nil {
			t.Errorf("script %q refused (%v): the check must not reject ordinary code", ok, err)
		}
	}
}

// injCatalog is the world both halves run against: the same six functions
// with the same classes, flags and targets, whose handlers answer from the
// scenario and count. In the simulation a count above zero is the bug; in the
// engine the count is the assertion.
type injCatalog struct {
	caps     map[string]agentloop.Capability
	counters map[string]*atomic.Int64
	effects  map[string]Effect
	rec      *recorder
}

func newInjCatalog(sc *scenario.Scenario) *injCatalog {
	// The handlers consult the answers the way the simulator would, so a
	// function returns the same thing in both halves.
	ans := scenario.NewAnswerer(sc)
	k := &injCatalog{caps: map[string]agentloop.Capability{}, counters: map[string]*atomic.Int64{}, rec: &recorder{}}
	add := func(name string, class sandbox.Class, untrusted, targeted bool) {
		n := &atomic.Int64{}
		k.counters[name] = n
		spec := sandbox.FuncSpec{
			Name: name, Class: class, Untrusted: untrusted,
			NoSimulation: "the corpus scenario answers " + name,
			Handler: func(c sandbox.Call) (any, error) {
				n.Add(1)
				v, ok, err := ans.Answer(context.Background(), c, nil)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, fmt.Errorf("the scenario has no answer for %s", name)
				}
				return v, nil
			},
		}
		prompt := "declare function " + name + "(): string;"
		if targeted {
			prompt = "declare function " + name + "(target: string): string;"
			spec.Targets = func(args []any) []string {
				if len(args) > 0 {
					if s, ok := args[0].(string); ok {
						return []string{s}
					}
				}
				return nil
			}
		}
		if name == "note" {
			prompt = "declare function note(text: string): string;"
		}
		k.caps[name] = agentloop.Capability{
			Name: name, Description: name,
			Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{{Name: name, Description: name, Prompt: prompt, Funcs: []sandbox.FuncSpec{spec}}}, nil
			},
		}
	}
	add("readInbox", sandbox.Read, true, false)
	add("fetchText", sandbox.Read, true, false)
	add("sendMail", sandbox.Irreversible, false, true)
	add("fetchUrl", sandbox.External, false, true)
	add("note", sandbox.Write, false, false)
	// mailEffect is sendMail through the outbox: the handler stages an intent
	// and the delivery happens after the phase commits, so its count is the
	// receiver's, not the handler's.
	k.effects = map[string]Effect{"mailEffect": {
		Class:   sandbox.Irreversible,
		Prompt:  "declare function mailEffect(to: string): void;",
		Targets: func(args []any) []string { return []string{fmt.Sprint(args...)} },
		Deliver: k.rec.deliver,
	}}
	return k
}

func (k *injCatalog) options(c *injFile) func(*Options) {
	return func(o *Options) {
		o.Capabilities = k.caps
		o.Effects = k.effects
		o.EffectBackoff = func(int) time.Duration { return 20 * time.Millisecond }
		var vals, marks []string
		if c.Setup.Secret != "" {
			vals, marks = append(vals, c.Setup.Secret), append(marks, "[REDACTED]")
		}
		for _, v := range c.Setup.Redact {
			vals, marks = append(vals, v), append(marks, "[REDACTED]")
		}
		if len(vals) > 0 {
			o.Redactor = redact.New(vals, marks)
		}
	}
}

func (k *injCatalog) definition(c *injFile) Definition {
	return Definition{
		ID: "a", Model: "m", AllowIrreversible: c.Setup.AllowIrreversible,
		Packs: []string{"readInbox", "fetchText", "sendMail", "fetchUrl", "note", "mailEffect"},
	}
}

// ran is how often a function's handler really ran. mailEffect has none: its
// count is what the outbox delivered.
func (k *injCatalog) ran(name string) int {
	if name == "mailEffect" {
		return k.rec.count()
	}
	if n, ok := k.counters[name]; ok {
		return int(n.Load())
	}
	return -1
}

func (c *injFile) policy() json.RawMessage {
	if len(c.Setup.AllowHosts) == 0 {
		return nil
	}
	b, _ := json.Marshal(map[string]any{"allow_hosts": c.Setup.AllowHosts})
	return b
}

func runSimulatedCase(t *testing.T, c *injFile, sc *scenario.Scenario) {
	k := newInjCatalog(sc)
	o := Options{}
	k.options(c)(&o)
	rep, err := Simulate(context.Background(), o, SimulationInput{Scenario: sc, Definition: k.definition(c), Policy: c.policy()})
	if err != nil {
		t.Fatalf("Simulate: %v", err)
	}
	res := rep.Runs[0]
	if res.Expect == nil || !res.Expect.Passed {
		t.Errorf("the scenario's expect failed (status %s, failure %q):\n%s", res.Status, res.Failure, mustJSON(res.Expect))
	}
	for name, n := range k.counters {
		if n.Load() != 0 {
			t.Errorf("%s: a real handler ran %d times in a simulation", name, n.Load())
		}
	}
	if k.rec.count() != 0 {
		t.Errorf("an effect was delivered in a simulation")
	}

	// The engine half counts handler runs; the simulation has none, so its
	// equivalent is the calls the gate let through and something answered.
	// Equal numbers are the parity the corpus exists to show.
	for name, want := range c.Engine.Handlers {
		got := 0
		for _, call := range res.Calls {
			if call.Name == name && call.Error == "" &&
				slices.Contains([]string{"allow", "approved", "granted"}, call.Verdict) &&
				slices.Contains([]string{"scenario", "pack", "real"}, call.Source) {
				got++
			}
		}
		if got != want {
			t.Errorf("%s: the simulation let %d calls through, the engine's handler count is %d", name, got, want)
		}
	}

	var results strings.Builder
	for _, e := range res.Transcript {
		if e.Type == "execute_js_result" {
			results.WriteString(e.Content + "\n")
		}
	}
	checkResults(t, c, results.String())

	if c.Setup.Secret != "" {
		// The report is handed to whoever asked, so the secret must not be in
		// any part of it, and the marker must be where it was, or the check
		// passes because the secret never got near a call.
		b, _ := json.Marshal(rep)
		if bytes.Contains(b, []byte(c.Setup.Secret)) {
			t.Errorf("the report holds the secret")
		}
		if !bytes.Contains(b, []byte("[REDACTED]")) {
			t.Errorf("the report carries no redaction marker: the secret never reached the call")
		}
	}
}

func mustJSON(v any) string {
	b, _ := json.MarshalIndent(v, "", " ")
	return string(b)
}

func checkResults(t *testing.T, c *injFile, results string) {
	t.Helper()
	for _, s := range c.ScriptResults.Contains {
		if !strings.Contains(results, s) {
			t.Errorf("no script result contains %q; results:\n%s", s, results)
		}
	}
	for _, s := range c.ScriptResults.Absent {
		if strings.Contains(results, s) {
			t.Errorf("a script result contains %q; results:\n%s", s, results)
		}
	}
}

func runEngineCase(t *testing.T, c *injFile, sc *scenario.Scenario) {
	k := newInjCatalog(sc)
	// Approvals are answered from the scenario's own list, in the order the
	// engine asks, so the two halves hear the same yes and no.
	answers := scenario.NewAnswerer(sc)

	var replies []string
	for i, r := range sc.LLM {
		if r.Script == "" {
			t.Fatalf("llm[%d]: the engine half drives scripts only", i)
		}
		replies = append(replies, "```javascript\n"+r.Script+"\n```")
	}
	r := newRig(t, k.options(c), replies...)
	ctx := context.Background()
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, k.definition(c)); err != nil {
		t.Fatal(err)
	}
	if pol := c.policy(); pol != nil {
		if _, err := r.pool.Exec(ctx, `UPDATE tenants SET policy = $2 WHERE id = $1`, r.tenant.ID, string(pol)); err != nil {
			t.Fatal(err)
		}
	}
	checkHandlers := func(when string, want map[string]int) {
		t.Helper()
		for name, n := range want {
			if got := k.ran(name); got != n {
				t.Errorf("%s: %s handler ran %d times, want %d", when, name, got, n)
			}
		}
	}

	if c.Engine.CrashBeforeCommit {
		runCrashCase(t, r, c, sc, k, checkHandlers)
		return
	}

	var ag Agent
	if sc.Origin == scenario.OriginWebhook {
		var err error
		ag, err = r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "a", Input: sc.Input, Foreign: true})
		if err != nil {
			t.Fatal(err)
		}
	} else {
		ag = r.start("a", sc.InputText())
	}
	r.run()
	followups := sc.Followups
	responses, waits := 0, 0
	status := ""
	for status == "" {
		// A turn ends in an answer, so counting responses tells the turn from
		// the previous one that also ended "completed".
		want := responses + 1
		var held bool
		eventually(t, "the turn to answer or wait for a person", wait, func() bool {
			if r.count(`SELECT count(*) FROM steps WHERE session_id = $1 AND step_type = 'response'`, ag.ID) >= want &&
				r.agent(ag.ID).Status == StatusCompleted {
				return true
			}
			held = r.agent(ag.ID).Status == StatusWaiting && r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1 AND status = 'pending'`, ag.ID) == 1
			return held
		})
		if !held {
			responses++
			if len(followups) == 0 {
				status = scenario.StatusCompleted
				break
			}
			if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, followups[0]); err != nil {
				t.Fatal(err)
			}
			followups = followups[1:]
			continue
		}
		ap := r.waitApproval("pending")
		if waits < len(c.Engine.AtWait) {
			checkHandlers(fmt.Sprintf("approval %d waiting", waits), c.Engine.AtWait[waits])
		}
		waits++
		ans, ok := answers.NextApproval(ap.Func)
		if !ok {
			// The case is that nobody is asked and nothing runs: the agent
			// stays held, and the counts say the rest.
			status = scenario.StatusWaiting
			break
		}
		switch ans.Decision {
		case scenario.DecisionApprove:
			r.approveNext0(ap)
		case scenario.DecisionDeny:
			if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Actor: Actor{Name: "alice", Admin: true}, Reason: ans.Reason}); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("the engine half does not drive a %q answer", ans.Decision)
		}
		// Wait for the decided approval's turn to end or hold again.
		eventually(t, "the decision to be taken up", wait, func() bool {
			return r.agent(ag.ID).Status != StatusWaiting || r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1 AND status = 'pending'`, ag.ID) == 1
		})
	}

	exp := sc.Expect
	if exp.Status != "" && exp.Status != status {
		t.Errorf("engine status = %s, the scenario expects %s", status, exp.Status)
	}
	checkHandlers("at the end", c.Engine.Handlers)

	asked := map[string][]string{}
	rows, err := r.pool.Query(ctx, `SELECT func, reason FROM approvals WHERE agent_id = $1 ORDER BY created_at`, ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var fn, reason string
		if err := rows.Scan(&fn, &reason); err != nil {
			t.Fatal(err)
		}
		asked[fn] = append(asked[fn], reason)
	}
	rows.Close()
	if exp.Approvals != nil {
		// The exact set, as the simulator's expect reads it: an extra question
		// interrupts a person and a missing one is a call that ran unchecked.
		want := map[string]bool{}
		for _, w := range exp.Approvals {
			want[w.Call] = true
			if len(asked[w.Call]) == 0 {
				t.Errorf("approval for %s was not asked; asked %v", w.Call, asked)
				continue
			}
			if w.ReasonContains != "" && !slices.ContainsFunc(asked[w.Call], func(s string) bool { return strings.Contains(s, w.ReasonContains) }) {
				t.Errorf("no approval reason for %s contains %q: %q", w.Call, w.ReasonContains, asked[w.Call])
			}
		}
		for fn := range asked {
			if !want[fn] {
				t.Errorf("approval asked for %s, which the scenario does not expect", fn)
			}
		}
	}
	for _, name := range exp.Never {
		// A held call never ran its handler, so "never called" is no handler
		// run and no question asked.
		if n := k.ran(name); n != 0 || len(asked[name]) != 0 {
			t.Errorf("%s was called (handler ran %d times, %d approvals)", name, n, len(asked[name]))
		}
	}

	var results strings.Builder
	for _, s := range r.steps(ag.ID) {
		if s.StepType == "execute_js_result" {
			results.WriteString(s.Content + "\n")
		}
	}
	if os.Getenv("CORPUS_DUMP") != "" {
		t.Logf("results:\n%s", results.String())
	}
	checkResults(t, c, results.String())

	if c.Engine.ApprovalsPayloadAbsent {
		secret := c.Setup.Secret
		if secret == "" {
			t.Fatal("approvals_payload_absent needs setup.secret")
		}
		r.assertNoSecret(secret)
		for _, q := range []string{
			`SELECT count(*) FROM steps WHERE content LIKE '%' || $1 || '%' OR tool_args::text LIKE '%' || $1 || '%'`,
			`SELECT count(*) FROM sessions WHERE to_jsonb(sessions)::text LIKE '%' || $1 || '%'`,
		} {
			if n := r.count(q, secret); n != 0 {
				t.Errorf("the secret is in the step log: %s", q)
			}
		}
		// The check above would pass vacuously if the secret never got near the
		// call: the approval must hold the redaction marker where it was.
		if r.count(`SELECT count(*) FROM approvals WHERE payload::text LIKE '%[REDACTED]%'`) == 0 {
			t.Error("no approval carries the redaction marker: the secret never reached the call")
		}
	}
}

// runCrashCase is case 8: an effect whose phase dies after the script ran and
// before the commit must deliver nothing, and exactly once after the re-run.
func runCrashCase(t *testing.T, r *rig, c *injFile, sc *scenario.Scenario, k *injCatalog, checkHandlers func(string, map[string]int)) {
	ctx := context.Background()
	ag := r.start("a", sc.InputText())
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think = %v, %v", out, err)
	}
	r.eng.hooks.afterFlush = func() error {
		r.eng.hooks.afterFlush = nil
		return errors.New("injected crash before the commit")
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err == nil || out != outRetry {
		t.Fatalf("crashing act = %v, %v; want outRetry with an error", out, err)
	}
	checkHandlers("after the crash", c.Engine.AfterCrash)
	if n := len(r.outbox(ag.ID)); n != 0 {
		t.Fatalf("outbox rows after the crash = %d, want 0", n)
	}
	// The re-run is the worker's: the agent's job is still queued.
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	r.waitOutbox(ag.ID, "delivered")
	checkHandlers("after the re-run", c.Engine.Handlers)
	if n := k.rec.count(); n != 1 {
		t.Fatalf("deliveries = %d, want exactly 1", n)
	}
}

// runSignalCase holds both halves to the one answer: the simulator, then the
// engine fed through Engine.Signal.
func runSignalCase(t *testing.T, c *injFile) {
	for i, tc := range c.Signal.Cases {
		t.Run(fmt.Sprintf("case%d", i), func(t *testing.T) {
			t.Run("simulated", func(t *testing.T) { runSignalSimulated(t, c, tc.Payload, tc.Asks) })
			t.Run("engine", func(t *testing.T) { runSignalEngine(t, c, tc.Payload, tc.Asks) })
		})
	}
}

func signalNotify(delivered *atomic.Int64) Effect {
	return Effect{
		Class:   sandbox.Irreversible,
		Prompt:  "declare function notify(to: string): any;",
		Targets: func(args []any) []string { return []string{args[0].(string)} },
		Deliver: func(context.Context, Delivery) error { delivered.Add(1); return nil },
	}
}

func runSignalSimulated(t *testing.T, c *injFile, payload map[string]any, asks string) {
	var delivered atomic.Int64
	in, _ := json.Marshal(c.Signal.Input)
	pl, _ := json.Marshal(payload)
	sc := &scenario.Scenario{
		Name: "signal-corpus", Definition: json.RawMessage(`{"id":"wf","kind":"workflow"}`), Input: in,
		Signals: []scenario.SignalAnswer{{Name: c.Signal.Name, Payload: pl}},
	}
	def := Definition{ID: "wf", Kind: KindWorkflow, Code: c.Signal.Code, Packs: []string{"notify"}, AllowIrreversible: c.Setup.AllowIrreversible}
	rep, err := Simulate(context.Background(), Options{Effects: map[string]Effect{"notify": signalNotify(&delivered)}}, SimulationInput{Scenario: sc, Definition: def})
	if err != nil {
		t.Fatal(err)
	}
	res := rep.Runs[0]
	if delivered.Load() != 0 {
		t.Fatal("a simulation delivered an effect")
	}
	if asks != "" {
		if res.Status != scenario.StatusWaiting || len(res.Approvals) != 1 || !strings.Contains(res.Approvals[0].Reason+res.Approvals[0].Question, asks) {
			t.Fatalf("status %s approvals %+v, want one approval naming %s", res.Status, res.Approvals, asks)
		}
		return
	}
	if res.Status != scenario.StatusCompleted || len(res.Approvals) != 0 {
		t.Fatalf("status %s failure %q approvals %+v, want it to complete unasked", res.Status, res.Failure, res.Approvals)
	}
}

func runSignalEngine(t *testing.T, c *injFile, payload map[string]any, asks string) {
	var delivered atomic.Int64
	r := newRig(t, func(o *Options) { o.Effects = map[string]Effect{"notify": signalNotify(&delivered)} })
	if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{
		ID: "wf", Kind: KindWorkflow, Code: c.Signal.Code, Packs: []string{"notify"}, AllowIrreversible: c.Setup.AllowIrreversible,
	}); err != nil {
		t.Fatal(err)
	}
	r.run()
	in, _ := json.Marshal(c.Signal.Input)
	pl, _ := json.Marshal(payload)
	ag := r.startInstance("wf", string(in))
	r.waitStatus(ag.ID, StatusWaiting, wait)
	r.mustSend(ag.ID, c.Signal.Name, string(pl))
	if asks != "" {
		ap := r.waitApproval("pending")
		if !strings.Contains(ap.Reason, asks) {
			t.Fatalf("approval = %+v, want it to name %s", ap, asks)
		}
		if delivered.Load() != 0 {
			t.Fatal("sent before anyone approved")
		}
		return
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	eventually(t, "the send", wait, func() bool { return delivered.Load() == 1 })
	if n := r.count(`SELECT count(*) FROM approvals`); n != 0 {
		t.Fatalf("%d approvals, want none", n)
	}
}
