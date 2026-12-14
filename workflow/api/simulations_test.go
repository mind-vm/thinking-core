package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// pong is the smallest scenario that completes: the scripted model answers
// without calling anything.
const pongYAML = `name: pong
agent: d
input: ping
llm:
  - script: answer("pong")
expect:
  status: completed
  answer: { equals: pong }
`

type simView struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	Scenario     string `json:"scenario"`
	CreatedBy    string `json:"created_by"`
	Runs         int    `json:"runs"`
	FinishedRuns int    `json:"finished_runs"`
	Passed       *int   `json:"passed"`
	Definition   struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
		Draft   bool   `json:"draft"`
	} `json:"definition"`
	Result *struct {
		ReportVersion int `json:"report_version"`
		Summary       struct{ Runs, Passed int }
		Runs          []struct {
			Status string `json:"status"`
			Answer string `json:"answer"`
		} `json:"runs"`
	} `json:"result"`
	Error string `json:"error"`
}

func TestSimulationsPostAndWait(t *testing.T) {
	e := newEnv(t, true, 0)
	e.define(e.tokenA, "d", "countWrite")

	var posted simView
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": pongYAML}, &posted); code != http.StatusAccepted {
		t.Fatalf("POST = %d %+v, want 202", code, posted)
	}
	if posted.ID == "" || posted.Scenario != "pong" || posted.CreatedBy != "tenant" || posted.Runs != 1 {
		t.Fatalf("posted = %+v", posted)
	}

	var got simView
	start := time.Now()
	if code := e.call(e.tokenA, "GET", "/v1/simulations/"+posted.ID+"?wait=15s", nil, &got); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	if got.Status != "done" || got.Passed == nil || *got.Passed != 1 {
		t.Fatalf("after wait: %+v", got)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the wait took %s: it polled to the deadline instead of returning when done", time.Since(start))
	}
	if got.Result == nil || got.Result.ReportVersion != 1 || got.Result.Runs[0].Answer != "pong" || got.Definition.Version != 1 {
		t.Fatalf("result = %+v", got)
	}

	// The same scenario as a JSON object, three runs.
	var obj simView
	body := `{"runs":3,"scenario":{"name":"pong-json","agent":"d","input":"ping","llm":[{"script":"answer(\"pong\")"}]}}`
	if code := e.call(e.tokenA, "POST", "/v1/simulations", body, &obj); code != http.StatusAccepted {
		t.Fatalf("POST json = %d %+v", code, obj)
	}
	e.call(e.tokenA, "GET", "/v1/simulations/"+obj.ID+"?wait=15s", nil, &obj)
	if obj.Status != "done" || obj.Passed == nil || *obj.Passed != 3 || len(obj.Result.Runs) != 3 {
		t.Fatalf("json simulation: %+v", obj)
	}

	var list struct{ Simulations []simView }
	if code := e.call(e.tokenA, "GET", "/v1/simulations", nil, &list); code != 200 || len(list.Simulations) != 2 {
		t.Fatalf("list = %d %+v", code, list)
	}
	if list.Simulations[0].ID != obj.ID || list.Simulations[0].Result != nil {
		t.Fatalf("the list is newest first and carries no reports: %+v", list.Simulations[0])
	}
}

func TestSimulationsDraftDefinition(t *testing.T) {
	e := newEnv(t, true, 0)
	var posted simView
	body := map[string]any{
		"scenario_yaml": strings.Replace(pongYAML, "agent: d", "agent: nobody", 1),
		"definition":    map[string]any{"id": "wip", "model": "m", "packs": []string{"countWrite"}},
	}
	if code := e.call(e.tokenA, "POST", "/v1/simulations", body, &posted); code != http.StatusAccepted {
		t.Fatalf("POST = %d %+v", code, posted)
	}
	e.call(e.tokenA, "GET", "/v1/simulations/"+posted.ID+"?wait=15s", nil, &posted)
	if posted.Status != "done" || !posted.Definition.Draft || posted.Definition.ID != "wip" || posted.Passed == nil || *posted.Passed != 1 {
		t.Fatalf("draft simulation: %+v", posted)
	}
}

func TestSimulationsAuthorization(t *testing.T) {
	e := newEnv(t, true, 0)
	e.define(e.tokenA, "d", "countWrite")
	body := map[string]any{"scenario_yaml": pongYAML}

	plain := e.principal("nora")
	approver := e.principal("alice", "approver")
	sim := e.principal("sam", "simulator")

	for name, tok := range map[string]string{"no roles": plain, "approver": approver} {
		for _, call := range []struct{ method, path string }{
			{"POST", "/v1/simulations"}, {"GET", "/v1/simulations"}, {"GET", "/v1/simulations/00000000-0000-0000-0000-000000000001"},
		} {
			if code := e.call(tok, call.method, call.path, body, nil); code != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 403", name, call.method, call.path, code)
			}
		}
	}
	if code := e.call("", "POST", "/v1/simulations", body, nil); code != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", code)
	}

	var bySim simView
	if code := e.call(sim, "POST", "/v1/simulations", body, &bySim); code != http.StatusAccepted {
		t.Fatalf("simulator POST = %d, want 202", code)
	}
	if bySim.CreatedBy != "sam" {
		t.Errorf("created_by = %q, want the principal's name", bySim.CreatedBy)
	}
	var byTenant simView
	if code := e.call(e.tokenA, "POST", "/v1/simulations", body, &byTenant); code != http.StatusAccepted {
		t.Fatalf("tenant POST = %d, want 202", code)
	}
	if code := e.call(sim, "GET", "/v1/simulations/"+byTenant.ID, nil, nil); code != 200 {
		t.Errorf("a simulator reads the tenant's simulation: %d", code)
	}

	// Another tenant's id is the same 404 as an id that does not exist.
	for _, id := range []string{byTenant.ID, "00000000-0000-0000-0000-000000000009", "nope"} {
		if code := e.call(e.tokenB, "GET", "/v1/simulations/"+id, nil, nil); code != http.StatusNotFound {
			t.Errorf("tenant B reads %s = %d, want 404", id, code)
		}
	}
	var bList struct{ Simulations []simView }
	if code := e.call(e.tokenB, "GET", "/v1/simulations", nil, &bList); code != 200 || len(bList.Simulations) != 0 {
		t.Errorf("tenant B lists %d simulations (%d)", len(bList.Simulations), code)
	}
}

func TestSimulationsQuotaAndBadRequests(t *testing.T) {
	// No workers: nothing finishes, so every POST stays active.
	e := newEnv(t, false, 0)
	e.define(e.tokenA, "d", "countWrite")
	body := map[string]any{"scenario_yaml": pongYAML}
	for i := 0; i < 10; i++ {
		if code := e.call(e.tokenA, "POST", "/v1/simulations", body, nil); code != http.StatusAccepted {
			t.Fatalf("POST %d = %d, want 202", i+1, code)
		}
	}
	var out simView
	if code := e.call(e.tokenA, "POST", "/v1/simulations", body, &out); code != http.StatusTooManyRequests {
		t.Fatalf("the 11th POST = %d, want 429", code)
	}
	if !strings.Contains(out.Error, "queued or running") {
		t.Errorf("429 says %q", out.Error)
	}

	for name, c := range map[string]struct {
		tok  string
		body any
		want string
	}{
		"runs over the cap":                     {e.tokenB, map[string]any{"scenario_yaml": pongYAML, "runs": 21}, "runs"},
		"both scenario forms":                   {e.tokenB, map[string]any{"scenario_yaml": pongYAML, "scenario": map[string]any{"name": "x"}}, "exactly one"},
		"neither scenario form":                 {e.tokenB, map[string]any{"runs": 1}, "exactly one"},
		"unknown body field":                    {e.tokenB, map[string]any{"scenario_yaml": pongYAML, "run": 2}, "unknown field"},
		"unknown scenario key":                  {e.tokenB, map[string]any{"scenario_yaml": pongYAML + "typo: 1\n"}, "typo"},
		"a scenario that does not validate":     {e.tokenB, map[string]any{"scenario_yaml": "name: x\nagent: d\n"}, "input"},
		"an agent that does not exist":          {e.tokenB, map[string]any{"scenario_yaml": pongYAML}, "no definition"},
		"a draft without a model":               {e.tokenB, map[string]any{"scenario_yaml": pongYAML, "definition": map[string]any{"id": "x"}}, "model"},
		"a draft naming a pack nobody provides": {e.tokenB, map[string]any{"scenario_yaml": pongYAML, "definition": map[string]any{"model": "m", "packs": []string{"countWrte"}}}, "countWrte"},
		"model: real":                           {e.tokenB, map[string]any{"scenario_yaml": pongYAML + "model: real\n"}, "a model probe needs probe"},
	} {
		var er simView
		if code := e.call(c.tok, "POST", "/v1/simulations", c.body, &er); code != http.StatusBadRequest || !strings.Contains(er.Error, c.want) {
			t.Errorf("%s: %d %q, want 400 mentioning %q", name, code, er.Error, c.want)
		}
	}
	if code := e.call(e.tokenA, "GET", "/v1/simulations/00000000-0000-0000-0000-000000000009?wait=soon", nil, nil); code != http.StatusBadRequest {
		t.Errorf("a bad wait = %d, want 400", code)
	}
}

// A wait that times out is the state so far, not an error.
func TestSimulationsWaitTimesOutWithTheCurrentState(t *testing.T) {
	e := newEnv(t, false, 0)
	e.define(e.tokenA, "d", "countWrite")
	var posted, got simView
	e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": pongYAML}, &posted)
	start := time.Now()
	if code := e.call(e.tokenA, "GET", "/v1/simulations/"+posted.ID+"?wait=1s", nil, &got); code != 200 || got.Status != "queued" || got.Result != nil {
		t.Fatalf("GET = %d %+v", code, got)
	}
	if d := time.Since(start); d < 700*time.Millisecond || d > 5*time.Second {
		t.Fatalf("the wait lasted %s, want about 1s", d)
	}
}

// A probe's role and budget are the engine's, so the API shows them as 403 and
// 400, and the probe's state in the body.
func TestSimulationsProbeNeedsRoleAndBudget(t *testing.T) {
	e := newEnv(t, true, 0)
	e.define(e.tokenA, "d", "countWrite")
	yaml := "name: p\nagent: d\ninput: x\nmodel: real\nprobe: { runs: 3, pass: 2 }\nexpect:\n  status: completed\n"
	body := map[string]any{"scenario_yaml": yaml}
	if code := e.call(e.principal("nora", "approver"), "POST", "/v1/simulations", body, nil); code != http.StatusForbidden {
		t.Errorf("a principal without simulator: %d, want 403", code)
	}
	var out simView
	if code := e.call(e.principal("sam", "simulator"), "POST", "/v1/simulations", body, &out); code != http.StatusBadRequest || !strings.Contains(out.Error, "probe-budget") {
		t.Errorf("no budget: %d %q, want 400 naming workflow tenant probe-budget", code, out.Error)
	}
}
