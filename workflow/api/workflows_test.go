package api_test

import (
	"net/http"
	"strings"
	"testing"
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

// A stored workflow named by a scenario must not be simulated as an agent:
// the snapshot would drop its kind and code, and the scripted model would
// "run" a definition that never asks a model.
func TestSimulationRefusesAStoredWorkflow(t *testing.T) {
	e := newEnv(t, false, 0)
	var put map[string]any
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/wf", map[string]any{"kind": "workflow", "code": "return 1;"}, &put); code != http.StatusCreated {
		t.Fatalf("PUT = %d %v", code, put)
	}
	var out map[string]any
	code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": strings.Replace(pongYAML, "agent: d", "agent: wf", 1)}, &out)
	if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "cannot be simulated yet") {
		t.Fatalf("POST = %d %v, want 400 saying a workflow cannot be simulated yet", code, out)
	}
}
