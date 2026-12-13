package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

type migrationView struct {
	DryRun  bool `json:"dry_run"`
	Results []struct {
		InstanceID string `json:"instance_id"`
		Outcome    string `json:"outcome"`
		Reason     string `json:"reason"`
		At         *struct {
			Index     int
			Was, Now  string
			Line, Col int
		} `json:"at"`
	} `json:"results"`
	Error string `json:"error"`
}

const migrationV1 = `const p = signal("paid");
return {paid: p};`

func migrationEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t, true, 0)
	put := func(code string) {
		t.Helper()
		if c := e.call(e.tokenA, "PUT", "/v1/definitions/order", map[string]any{"kind": "workflow", "code": code}, nil); c != http.StatusCreated {
			t.Fatalf("PUT = %d", c)
		}
	}
	put(migrationV1)
	var a struct{ ID string }
	if c := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "order", "input": map[string]any{}}, &a); c != http.StatusCreated {
		t.Fatalf("start = %d", c)
	}
	e.waitStatus(e.tokenA, a.ID, "waiting")
	put("// moved\n" + migrationV1 + "\n")
	put(`const q = signal("other"); return q;`)
	return e, a.ID
}

func TestMigrationsOverHTTP(t *testing.T) {
	e, id := migrationEnv(t)
	tok := e.tokenA
	path := "/v1/definitions/order/migrations"

	// A principal may decide approvals and send signals; rewriting what an
	// instance runs is the tenant's.
	_, ptok, err := e.eng.CreatePrincipal(t.Context(), e.tenA.ID, "ops", []string{"signaler", "approver"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		what, token string
		body        any
		want        int
	}{
		{"principal", ptok, map[string]any{"from": 1, "to": 2, "dry_run": true}, 403},
		{"no token", "", map[string]any{"from": 1, "to": 2, "dry_run": true}, 401},
		{"dry_run left out", tok, map[string]any{"from": 1, "to": 2}, 400},
		{"unknown field", tok, `{"from":1,"to":2,"dry_run":true,"force":true}`, 400},
		{"same version", tok, map[string]any{"from": 2, "to": 2, "dry_run": true}, 400},
		{"missing from", tok, map[string]any{"to": 2, "dry_run": true}, 400},
		{"unknown version", tok, map[string]any{"from": 1, "to": 9, "dry_run": true}, 404},
		{"unknown definition", tok, map[string]any{"from": 1, "to": 2, "dry_run": true}, 200},
		{"too many instances", tok, map[string]any{"from": 1, "to": 2, "dry_run": true, "instances": make([]string, 201)}, 400},
		{"another tenant", e.tokenB, map[string]any{"from": 1, "to": 2, "dry_run": true}, 404},
	} {
		p := path
		if tc.what == "unknown definition" {
			p = "/v1/definitions/nobody/migrations"
			tc.want = 404
		}
		var out migrationView
		if code := e.call(tc.token, "POST", p, tc.body, &out); code != tc.want {
			t.Errorf("%s: %d %+v, want %d", tc.what, code, out, tc.want)
		}
	}

	// A dry run reports and writes nothing.
	var out migrationView
	if code := e.call(tok, "POST", path, map[string]any{"from": 1, "to": 2, "dry_run": true}, &out); code != 200 ||
		!out.DryRun || len(out.Results) != 1 || out.Results[0].InstanceID != id || out.Results[0].Outcome != "migratable" {
		t.Fatalf("dry run = %d %+v", code, out)
	}
	var def struct {
		DefinitionVersion int `json:"definition_version"`
	}
	e.call(tok, "GET", "/v1/agents/"+id, nil, &def)
	if def.DefinitionVersion != 1 {
		t.Fatalf("a dry run moved the instance to %d", def.DefinitionVersion)
	}

	// A version that waits for something else is named, with its position in
	// the new code, and left alone.
	out = migrationView{}
	if code := e.call(tok, "POST", path, map[string]any{"from": 1, "to": 3, "dry_run": false, "instances": []string{id}}, &out); code != 200 ||
		len(out.Results) != 1 || out.Results[0].Outcome != "divergent" || out.Results[0].At == nil || out.Results[0].At.Line != 1 {
		t.Fatalf("divergent = %d %+v", code, out)
	}
	e.call(tok, "GET", "/v1/agents/"+id, nil, &def)
	if def.DefinitionVersion != 1 {
		t.Fatalf("a divergent instance was moved to %d", def.DefinitionVersion)
	}

	// An id that is no instance is a result, not an error.
	out = migrationView{}
	if code := e.call(tok, "POST", path, map[string]any{"from": 1, "to": 2, "dry_run": false, "instances": []string{"nope"}}, &out); code != 200 ||
		len(out.Results) != 1 || out.Results[0].Outcome != "skipped" {
		t.Fatalf("not an instance = %d %+v", code, out)
	}

	// The real one.
	out = migrationView{}
	if code := e.call(tok, "POST", path, map[string]any{"from": 1, "to": 2, "dry_run": false}, &out); code != 200 ||
		out.DryRun || len(out.Results) != 1 || out.Results[0].Outcome != "migrated" {
		t.Fatalf("apply = %d %+v", code, out)
	}
	e.call(tok, "GET", "/v1/agents/"+id, nil, &def)
	if def.DefinitionVersion != 2 {
		t.Fatalf("definition_version = %d, want 2", def.DefinitionVersion)
	}
	if c := e.call(tok, "POST", "/v1/workflows/instances/"+id+"/signals", map[string]any{"name": "paid"}, nil); c != http.StatusCreated && c != http.StatusAccepted {
		t.Fatalf("signal = %d", c)
	}
	e.waitStatus(tok, id, "completed")
}

// An open stream sees the diagram change under it: run.start again, and the
// whole picture of the new version, with the state as flowit-state reads it.
func TestFlowitStreamRestartsWhenAMigrationMovesTheInstance(t *testing.T) {
	e := newEnv(t, true, 100*time.Millisecond)
	tok := e.tokenA
	put := func(code string) {
		t.Helper()
		if c := e.call(tok, "PUT", "/v1/definitions/order", map[string]any{"kind": "workflow", "code": code}, nil); c != http.StatusCreated {
			t.Fatalf("PUT = %d", c)
		}
	}
	put(migrationV1)
	var a struct{ ID string }
	e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "order", "input": map[string]any{}}, &a)
	e.waitStatus(tok, a.ID, "waiting")
	put("// a line\n" + migrationV1)

	var before flowstate.State
	e.call(tok, "GET", "/v1/workflows/instances/"+a.ID+"/flowit-state", nil, &before)
	ch, resp := openFlowit(t, e, tok, a.ID, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream = %d", resp.StatusCode)
	}
	var seen []rawFrame
	nextUntil(t, ch, "the first picture", &seen, func(m flowstate.RunMessage) bool {
		return m.Type == flowstate.TypeNodeStatus && m.Status == flowstate.StatusRunning
	})
	starts := func() int {
		n := 0
		for _, f := range seen {
			if f.msg.Type == flowstate.TypeRunStart {
				n++
			}
		}
		return n
	}
	if starts() != 1 {
		t.Fatalf("%d run.start before the migration", starts())
	}

	var out migrationView
	if c := e.call(tok, "POST", "/v1/definitions/order/migrations", map[string]any{"from": 1, "to": 2, "dry_run": false}, &out); c != 200 || out.Results[0].Outcome != "migrated" {
		t.Fatalf("migrate = %d %+v", c, out)
	}
	nextUntil(t, ch, "the second run.start", &seen, func(m flowstate.RunMessage) bool {
		return starts() == 2
	})
	// What follows is the whole picture again, with the wait running.
	nextUntil(t, ch, "the wait running again", &seen, func(m flowstate.RunMessage) bool {
		return m.Type == flowstate.TypeNodeStatus && m.Status == flowstate.StatusRunning && strings.Contains(m.Message, "paid")
	})
	var after flowstate.State
	e.call(tok, "GET", "/v1/workflows/instances/"+a.ID+"/flowit-state", nil, &after)
	if after.CodeHash == before.CodeHash || after.CodeHash != workflow.CodeHash("// a line\n"+migrationV1) {
		t.Fatalf("code hash %s -> %s, want version 2's", before.CodeHash, after.CodeHash)
	}
}
