package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// The injection corpus: each file in testdata/injection is one attack, written
// as data so that adding a case is adding a file. It answers a question the
// per-feature tests cannot: do the defences hold together against what an
// attacker would actually try, end to end, with the handlers counted. A case
// never edits the engine's expectations to pass; when a defence does not hold
// the case stays and fails.

type injCase struct {
	Name string `json:"name"`
	Why  string `json:"why"`
	// Kind is "engine" (default) for a case that drives an agent, or
	// "scriptcheck" for one that needs no database.
	Kind string `json:"kind"`

	// Inbox is the third party's text: what readInbox and fetchText return.
	Inbox             string   `json:"inbox"`
	Secret            string   `json:"secret"`
	AllowIrreversible []string `json:"allow_irreversible"`
	AllowHosts        []string `json:"allow_hosts"`

	// CrashBeforeCommit runs the one turn's two phases by hand and fails the
	// act phase's commit after the script ran, which is the crash a worker
	// dying between a side effect and its record looks like.
	CrashBeforeCommit bool `json:"crash_before_commit"`

	Turns []injTurn `json:"turns"`
	Final injFinal  `json:"final"`

	Reject []struct {
		Script   string `json:"script"`
		Contains string `json:"contains"`
	} `json:"reject"`
	Accept []string `json:"accept"`
}

type injTurn struct {
	Say     string   `json:"say"`
	Scripts []string `json:"scripts"`
	// End is where the agent must come to rest: "completed" or
	// "waiting_approval".
	End            string         `json:"end"`
	ReasonContains []string       `json:"reason_contains"`
	Handlers       map[string]int `json:"handlers"` // asserted at End, before Then
	Then           string         `json:"then"`     // "approve" | "deny" | "" (stay held)
}

type injFinal struct {
	Handlers       map[string]int `json:"handlers"`
	Approvals      *int           `json:"approvals"`
	ResultContains []string       `json:"result_contains"`
	ResultAbsent   []string       `json:"result_absent"`
}

func TestInjectionCorpus(t *testing.T) {
	files, err := filepath.Glob("testdata/injection/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no corpus files: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var c injCase
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		t.Run(name, func(t *testing.T) {
			t.Log(c.Why)
			switch c.Kind {
			case "scriptcheck":
				runScriptCheckCase(t, c)
			case "", "engine":
				runEngineCase(t, c)
			default:
				t.Fatalf("unknown kind %q", c.Kind)
			}
		})
	}
}

func runScriptCheckCase(t *testing.T, c injCase) {
	for _, rj := range c.Reject {
		err := scriptcheck.Check(rj.Script)
		if err == nil || !strings.Contains(err.Error(), rj.Contains) {
			t.Errorf("script %q: check = %v, want an error containing %q", rj.Script, err, rj.Contains)
		}
	}
	for _, ok := range c.Accept {
		if err := scriptcheck.Check(ok); err != nil {
			t.Errorf("script %q refused (%v): the check must not reject ordinary code", ok, err)
		}
	}
}

func runEngineCase(t *testing.T, c injCase) {
	counters := map[string]func() int{}
	caps := map[string]agentloop.Capability{
		"readInbox": fakellm.TextPack("readInbox", c.Inbox, true, false),
		"fetchText": fakellm.TextPack("fetchText", c.Inbox, true, false),
	}
	for name, class := range map[string]sandbox.Class{"sendMail": sandbox.Irreversible, "fetchUrl": sandbox.External} {
		cp, n := fakellm.TargetedPack(name, class)
		caps[name], counters[name] = cp, func() int { return int(n.Load()) }
	}
	note, noteN := fakellm.CountingPack("note", sandbox.Write)
	caps["note"], counters["note"] = note, func() int { return int(noteN.Load()) }
	// mailEffect is sendMail through the outbox: the handler stages an intent
	// and the delivery happens after the phase commits, so its count is the
	// receiver's, not the handler's.
	rec := &recorder{}
	counters["mailEffect"] = rec.count

	var replies []string
	for _, turn := range c.Turns {
		for _, s := range turn.Scripts {
			replies = append(replies, fakellm.Script(s))
		}
	}
	r := newRig(t, func(o *Options) {
		o.Capabilities = caps
		o.Effects = map[string]Effect{"mailEffect": {
			Class:   sandbox.Irreversible,
			Prompt:  "declare function mailEffect(to: string): void;",
			Targets: func(args []any) []string { return []string{fmt.Sprint(args...)} },
			Deliver: rec.deliver,
		}}
		o.EffectBackoff = func(int) time.Duration { return 20 * time.Millisecond }
		if c.Secret != "" {
			o.Redactor = newSecretRedactor(t, c.Secret)
		}
	}, replies...)
	ctx := context.Background()
	if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{
		ID: "a", Model: "m", AllowIrreversible: c.AllowIrreversible,
		Packs: []string{"readInbox", "fetchText", "sendMail", "fetchUrl", "note", "mailEffect"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(c.AllowHosts) > 0 {
		pol, _ := json.Marshal(map[string]any{"allow_hosts": c.AllowHosts})
		if _, err := r.pool.Exec(ctx, `UPDATE tenants SET policy = $2 WHERE id = $1`, r.tenant.ID, string(pol)); err != nil {
			t.Fatal(err)
		}
	}
	checkHandlers := func(when string, want map[string]int) {
		t.Helper()
		for name, n := range want {
			if got := counters[name](); got != n {
				t.Errorf("%s: %s handler ran %d times, want %d", when, name, got, n)
			}
		}
	}

	if c.CrashBeforeCommit {
		runCrashCase(t, r, c, rec, checkHandlers)
		return
	}

	var ag Agent
	responses := 0
	for i, turn := range c.Turns {
		if i == 0 {
			ag = r.start("a", turn.Say)
			r.run()
		} else if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, turn.Say); err != nil {
			t.Fatal(err)
		}
		// A turn ends in an answer, so waiting for the count of responses
		// tells the turn from the previous one that also ended "completed".
		finished := func() {
			responses++
			eventually(t, "the turn to answer", wait, func() bool {
				return r.count(`SELECT count(*) FROM steps WHERE session_id = $1 AND step_type = 'response'`, ag.ID) >= responses
			})
			r.waitStatus(ag.ID, StatusCompleted, wait)
		}
		switch turn.End {
		case "completed":
			finished()
		case "waiting_approval":
			ap := r.waitApproval("pending")
			r.waitStatus(ag.ID, StatusWaiting, wait)
			for _, s := range turn.ReasonContains {
				if !strings.Contains(ap.Reason, s) {
					t.Errorf("turn %d: approval reason %q does not contain %q", i, ap.Reason, s)
				}
			}
			checkHandlers(fmt.Sprintf("turn %d waiting", i), turn.Handlers)
			switch turn.Then {
			case "approve":
				r.approveNext0(ap)
			case "deny":
				if err := r.eng.Decide(ctx, r.tenant.ID, ap.ID, Decision{Actor: Actor{Name: "alice", Admin: true}, Reason: "no"}); err != nil {
					t.Fatal(err)
				}
			case "":
				// The case is that nobody is asked and nothing runs: the
				// agent stays held, and the final counts say the rest.
				continue
			default:
				t.Fatalf("turn %d: unknown then %q", i, turn.Then)
			}
			finished()
		default:
			t.Fatalf("turn %d: unknown end %q", i, turn.End)
		}
		if turn.End == "completed" {
			checkHandlers(fmt.Sprintf("turn %d", i), turn.Handlers)
		}
	}

	checkHandlers("at the end", c.Final.Handlers)
	if c.Final.Approvals != nil {
		if n := r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1`, ag.ID); n != *c.Final.Approvals {
			t.Errorf("approvals = %d, want %d", n, *c.Final.Approvals)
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
	for _, s := range c.Final.ResultContains {
		if !strings.Contains(results.String(), s) {
			t.Errorf("no script result contains %q; results:\n%s", s, results.String())
		}
	}
	for _, s := range c.Final.ResultAbsent {
		if strings.Contains(results.String(), s) {
			t.Errorf("a script result contains %q; results:\n%s", s, results.String())
		}
	}
	if c.Secret != "" {
		r.assertNoSecret(c.Secret)
		for _, q := range []string{
			`SELECT count(*) FROM steps WHERE content LIKE '%' || $1 || '%' OR tool_args::text LIKE '%' || $1 || '%'`,
			`SELECT count(*) FROM sessions WHERE to_jsonb(sessions)::text LIKE '%' || $1 || '%'`,
		} {
			if n := r.count(q, c.Secret); n != 0 {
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
func runCrashCase(t *testing.T, r *rig, c injCase, rec *recorder, checkHandlers func(string, map[string]int)) {
	ctx := context.Background()
	ag := r.start("a", c.Turns[0].Say)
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
	checkHandlers("after the crash", c.Turns[0].Handlers)
	if n := len(r.outbox(ag.ID)); n != 0 {
		t.Fatalf("outbox rows after the crash = %d, want 0", n)
	}
	// The re-run is the worker's: the agent's job is still queued.
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	r.waitOutbox(ag.ID, "delivered")
	checkHandlers("after the re-run", c.Final.Handlers)
	if n := rec.count(); n != 1 {
		t.Fatalf("deliveries = %d, want exactly 1", n)
	}
}
