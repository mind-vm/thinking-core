package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// A workflow is published, read back, started with an input and read as
// completed with its output, all over HTTP; and what the engine refuses
// reaches the client as the status it deserves.
func TestWorkflowOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	e.define(tok, "clerk")

	var put map[string]any
	code := e.call(tok, "PUT", "/v1/definitions/total", map[string]any{
		"kind": "workflow", "description": "adds", "agents": []string{"clerk"},
		"code": "stage(\"sum\");\nreturn { total: input.a + input.b };",
	}, &put)
	if code != http.StatusCreated || put["code_hash"] == "" || put["agents"].(map[string]any)["clerk"].(float64) != 1 {
		t.Fatalf("PUT workflow = %d %v", code, put)
	}

	var def struct {
		Kind, Code string
		CodeHash   string `json:"code_hash"`
		Version    int
		Agents     map[string]int
		Model      string
	}
	if code := e.call(tok, "GET", "/v1/definitions/total", nil, &def); code != http.StatusOK ||
		def.Kind != "workflow" || !strings.Contains(def.Code, "stage(") || def.CodeHash != put["code_hash"] || def.Agents["clerk"] != 1 || def.Model != "" {
		t.Fatalf("GET definition = %d %+v", code, def)
	}
	// The language arrives at the engine, which here knows only its own.
	var refused map[string]any
	if code := e.call(tok, "PUT", "/v1/definitions/total", map[string]any{"kind": "workflow", "language": "python", "code": "x"}, &refused); code != http.StatusBadRequest ||
		!strings.Contains(refused["error"].(string), "it knows: javascript") {
		t.Errorf("PUT in an unknown language = %d %v", code, refused)
	}
	if code := e.call(tok, "GET", "/v1/definitions/total/versions/1", nil, nil); code != http.StatusOK {
		t.Fatalf("GET version 1 = %d", code)
	}
	for _, path := range []string{"/v1/definitions/total/versions/2", "/v1/definitions/total/versions/x", "/v1/definitions/nobody"} {
		if code := e.call(tok, "GET", path, nil, nil); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
	if code := e.call(e.tokenB, "GET", "/v1/definitions/total", nil, nil); code != http.StatusNotFound {
		t.Errorf("another tenant read the definition: %d", code)
	}

	var a struct {
		ID, Status, Kind, Stage string
		Output                  *string
	}
	if code := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "total", "input": map[string]any{"a": 2, "b": 3}}, &a); code != http.StatusCreated || a.Kind != "workflow" {
		t.Fatalf("POST agent = %d %+v", code, a)
	}
	e.waitStatus(tok, a.ID, "completed")
	e.call(tok, "GET", "/v1/agents/"+a.ID, nil, &a)
	if a.Output == nil || *a.Output != `{"total":5}` || a.Stage != "sum" {
		t.Fatalf("agent = %+v", a)
	}

	// What is refused, and why it is that status.
	for _, tc := range []struct {
		name, method, path string
		body               any
		want               int
	}{
		{"invalid code", "PUT", "/v1/definitions/bad", map[string]any{"kind": "workflow", "code": "if (input.x) { return 1; }"}, http.StatusBadRequest},
		{"unknown agent", "PUT", "/v1/definitions/bad", map[string]any{"kind": "workflow", "code": "return 1;", "agents": []string{"ghost"}}, http.StatusBadRequest},
		{"bad agent ref", "PUT", "/v1/definitions/bad", map[string]any{"kind": "workflow", "code": "return 1;", "agents": []string{"clerk@x"}}, http.StatusBadRequest},
		{"agent without model", "PUT", "/v1/definitions/bad", map[string]any{"kind": "agent"}, http.StatusBadRequest},
		{"workflow without input", "POST", "/v1/agents", map[string]any{"definition": "total", "message": "hi"}, http.StatusBadRequest},
		{"agent with input as message", "POST", "/v1/agents", map[string]any{"definition": "clerk", "input": "hi", "message": "hi"}, http.StatusBadRequest},
		{"message to a workflow", "POST", "/v1/agents/" + a.ID + "/messages", map[string]any{"message": "hi"}, http.StatusConflict},
	} {
		var out map[string]any
		if code := e.call(tok, tc.method, tc.path, tc.body, &out); code != tc.want {
			t.Errorf("%s = %d %v, want %d", tc.name, code, out, tc.want)
		}
	}
}

// A stored workflow named by a scenario is simulated as the workflow it is,
// with its stages and output in the report, and its snapshot is the
// {workflow, agents} shape.
func TestSimulationOfAStoredWorkflow(t *testing.T) {
	e := newEnv(t, true, 0)
	var put map[string]any
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/wf", map[string]any{"kind": "workflow", "code": "stage(\"one\");\nreturn { got: input.n };"}, &put); code != http.StatusCreated {
		t.Fatalf("PUT = %d %v", code, put)
	}
	yaml := "name: wf-sim\nworkflow: wf\ninput: { n: 7 }\nexpect:\n  stages: [one]\n  output: { got: 7 }\n"
	var out struct {
		ID, Status string
		Passed     *int
		Definition struct {
			ID      string
			Version int
		}
		Result struct {
			Runs []struct {
				Stages []string
				Output map[string]any
			}
		}
	}
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": yaml}, &out); code != http.StatusAccepted {
		t.Fatalf("POST = %d %+v", code, out)
	}
	e.call(e.tokenA, "GET", "/v1/simulations/"+out.ID+"?wait=15s", nil, &out)
	if out.Status != "done" || out.Passed == nil || *out.Passed != 1 || out.Definition.ID != "wf" || out.Definition.Version != 1 {
		t.Fatalf("simulation = %+v", out)
	}

	// The scenario's kind must match: an agent: that names a workflow is the
	// caller's mistake, told as such.
	var bad map[string]any
	code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": "name: x\nagent: wf\ninput: hi\nllm:\n  - text: x\n"}, &bad)
	if code != http.StatusBadRequest || !strings.Contains(bad["error"].(string), "is a workflow") {
		t.Fatalf("agent: naming a workflow = %d %v", code, bad)
	}
}

// Killing a version over HTTP answers how many it stopped, retires the
// version (a start is then a 409), and is the tenant's admin to do; unwatch
// closes the watch.
func TestKillVersionAndUnwatchOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	for i := 0; i < 2; i++ {
		if code := e.call(tok, "PUT", "/v1/definitions/napper", map[string]any{
			"kind": "workflow", "code": "sleep(3600000);\nreturn 1;", "watch_count": 3,
		}, nil); code != http.StatusCreated {
			t.Fatalf("PUT = %d", code)
		}
	}
	var a struct {
		ID      string
		Watched bool
	}
	if code := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "napper", "version": 1, "input": 1}, &a); code != http.StatusCreated || !a.Watched {
		t.Fatalf("POST agent = %d %+v, want a watched instance", code, a)
	}
	e.waitStatus(tok, a.ID, "sleeping")

	var def struct {
		WatchCount int `json:"watch_count"`
	}
	if e.call(tok, "GET", "/v1/definitions/napper/versions/1", nil, &def); def.WatchCount != 3 {
		t.Fatalf("watch_count = %d, want 3", def.WatchCount)
	}
	if code := e.call(e.tokenB, "POST", "/v1/definitions/napper/versions/1/kill", nil, nil); code != http.StatusNotFound {
		t.Fatalf("another tenant killed a version: %d", code)
	}
	var out map[string]int
	if code := e.call(tok, "POST", "/v1/definitions/napper/versions/1/kill?hard=true", nil, &out); code != http.StatusOK || out["killed"] != 1 {
		t.Fatalf("kill = %d %v, want {killed:1}", code, out)
	}
	e.waitStatus(tok, a.ID, "killed")
	if code := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "napper", "version": 1, "input": 1}, nil); code != http.StatusConflict {
		t.Fatalf("start on a killed version = %d, want 409", code)
	}
	if code := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "napper", "version": 2, "input": 1}, nil); code != http.StatusCreated {
		t.Fatalf("start on the other version = %d, want 201", code)
	}
	for _, p := range []string{"/v1/definitions/napper/versions/9/kill", "/v1/definitions/napper/versions/x/kill", "/v1/definitions/nobody/versions/1/kill"} {
		if code := e.call(tok, "POST", p, nil, nil); code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", p, code)
		}
	}
	if code := e.call(tok, "POST", "/v1/definitions/napper/versions/2/unwatch", nil, nil); code != http.StatusNoContent {
		t.Fatalf("unwatch = %d", code)
	}
	var d2 struct {
		WatchEndedAt *string `json:"watch_ended_at"`
	}
	if e.call(tok, "GET", "/v1/definitions/napper/versions/2", nil, &d2); d2.WatchEndedAt == nil {
		t.Fatal("unwatch left the watch open")
	}
}

// A schema the engine cannot enforce is the client's to fix: 400, naming the
// keyword, and nothing is published.
func TestOutputSchemaOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	var out map[string]any
	code := e.call(tok, "PUT", "/v1/definitions/clerk", map[string]any{
		"model":         "m",
		"output_schema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string", "pattern": "^x"}}},
	}, &out)
	if code != http.StatusBadRequest || !strings.Contains(strings.ToLower(joinValues(out)), `"pattern"`) {
		t.Fatalf("PUT with an unsupported keyword = %d %v, want 400 naming it", code, out)
	}
	if code := e.call(tok, "GET", "/v1/definitions/clerk", nil, nil); code != http.StatusNotFound {
		t.Fatalf("a refused definition was stored: %d", code)
	}
	if code := e.call(tok, "PUT", "/v1/definitions/clerk", map[string]any{
		"model": "m", "output_schema": map[string]any{"type": "object", "required": []string{"a"}},
	}, nil); code != http.StatusCreated {
		t.Fatalf("PUT with a supported schema = %d", code)
	}
}

func joinValues(m map[string]any) string {
	var b strings.Builder
	for _, v := range m {
		if s, ok := v.(string); ok {
			b.WriteString(s)
		}
	}
	return b.String()
}

// A workflow that starts an agent shows it: the child names its parent, and
// the parent's children are listed by the filter, in the tenant's own view.
func TestChildrenOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(`answer("five")`))
	tok := e.tokenA
	e.define(tok, "clerk")
	if code := e.call(tok, "PUT", "/v1/definitions/boss", map[string]any{
		"kind": "workflow", "agents": []string{"clerk"}, "code": `return agent("clerk", "count to five");`,
	}, nil); code != http.StatusCreated {
		t.Fatalf("PUT = %d", code)
	}
	var a struct {
		ID       string
		ParentID string `json:"parent_id"`
		Output   *string
	}
	if code := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "boss", "input": nil}, &a); code != http.StatusCreated || a.ParentID != "" {
		t.Fatalf("POST = %d %+v", code, a)
	}
	e.waitStatus(tok, a.ID, "completed")
	e.call(tok, "GET", "/v1/agents/"+a.ID, nil, &a)
	if a.Output == nil || *a.Output != `"five"` {
		t.Fatalf("output = %v", a.Output)
	}

	var list struct {
		Agents []struct {
			ID       string
			ParentID string `json:"parent_id"`
			Status   string
		}
	}
	if code := e.call(tok, "GET", "/v1/agents?parent="+a.ID, nil, &list); code != http.StatusOK ||
		len(list.Agents) != 1 || list.Agents[0].ParentID != a.ID || list.Agents[0].Status != "completed" {
		t.Fatalf("children = %d %+v", code, list)
	}
	if code := e.call(tok, "GET", "/v1/agents?parent="+a.ID+"&status=failed", nil, &list); code != http.StatusOK || len(list.Agents) != 0 {
		t.Fatalf("children filtered by status = %d %+v", code, list)
	}
	if code := e.call(e.tokenB, "GET", "/v1/agents?parent="+a.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("another tenant listed the children: %d", code)
	}
}
