package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

const shadowYAML = `name: shadowpong
agent: d
input: placeholder
shadow: {}
`

type shadowView struct {
	simView
	Sources    int      `json:"sources"`
	CostMicros *int64   `json:"cost_micros"`
	ExpiresAt  string   `json:"expires_at"`
	Hosts      []string `json:"hosts"`
	Result     *struct {
		Runs []struct {
			Status string `json:"status"`
			Source *struct {
				InstanceID string `json:"instance_id"`
			} `json:"source"`
		} `json:"runs"`
	} `json:"result"`
}

// shadowEnv is a stack whose tenant has a shadow budget and a priced agent d:
// a shadow run refuses both a missing budget and an unpriced definition.
func shadowEnv(t *testing.T, workers bool, tune func(*workflow.Options), replies ...string) *env {
	t.Helper()
	e := newEnvWith(t, tune, workers, 0, replies...)
	body := map[string]any{"model": "m", "packs": []string{"countWrite"},
		"pricing": map[string]any{"input_micros_per_mtok": 1000000, "output_micros_per_mtok": 1000000}}
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/d", body, nil); code != http.StatusCreated {
		t.Fatalf("PUT definition = %d", code)
	}
	budget := int64(1_000_000)
	if err := e.eng.SetShadowBudget(context.Background(), e.tenA.ID, &budget); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestShadowRunsPostAndGet(t *testing.T) {
	pong := fakellm.Script(`answer("pong")`)
	e := shadowEnv(t, true, nil, pong, pong)
	shadower := e.principal("sam", "shadow")
	src := e.start(e.tokenA, "d", "hello")
	e.waitStatus(e.tokenA, src.ID, "completed")

	var posted shadowView
	body := map[string]any{"scenario_yaml": shadowYAML, "instances": []string{src.ID}}
	if code := e.call(shadower, "POST", "/v1/shadow-runs", body, &posted); code != http.StatusAccepted {
		t.Fatalf("POST = %d %+v", code, posted)
	}
	if posted.ID == "" || posted.Runs != 1 || posted.Sources != 1 || posted.CreatedBy != "sam" ||
		posted.ExpiresAt == "" || posted.Hosts == nil || len(posted.Hosts) != 0 || posted.CostMicros == nil {
		t.Fatalf("posted shape = %+v", posted)
	}

	var got shadowView
	if code := e.call(shadower, "GET", "/v1/shadow-runs/"+posted.ID+"?wait=20s", nil, &got); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	if got.Status != "done" || got.Result == nil || len(got.Result.Runs) != 1 ||
		got.Result.Runs[0].Source == nil || got.Result.Runs[0].Source.InstanceID != src.ID {
		t.Fatalf("after wait: %+v", got)
	}

	var list struct {
		ShadowRuns []shadowView `json:"shadow_runs"`
	}
	if code := e.call(e.tokenA, "GET", "/v1/shadow-runs", nil, &list); code != 200 || len(list.ShadowRuns) != 1 ||
		list.ShadowRuns[0].ID != posted.ID || list.ShadowRuns[0].Result != nil {
		t.Fatalf("list = %d %+v: the tenant token (admin) lists, newest first, without reports", code, list)
	}

	if code := e.call(shadower, "DELETE", "/v1/shadow-runs/"+posted.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204", code)
	}
	if code := e.call(shadower, "GET", "/v1/shadow-runs/"+posted.ID, nil, nil); code != 404 {
		t.Fatalf("GET after DELETE = %d, want 404", code)
	}
	if code := e.call(shadower, "DELETE", "/v1/shadow-runs/"+posted.ID, nil, nil); code != 404 {
		t.Fatalf("second DELETE = %d, want 404", code)
	}
}

// The simulator role is the authoring assistant's. A shadow report holds
// production data, so every shadow route and every simulation route that
// could show one must refuse it.
func TestShadowRunsAreNotForTheSimulator(t *testing.T) {
	pong := fakellm.Script(`answer("pong")`)
	e := shadowEnv(t, true, nil, pong)
	sim := e.principal("sim", "simulator")
	shadower := e.principal("sam", "shadow")
	nobody := e.principal("nobody")

	var posted shadowView
	if code := e.call(shadower, "POST", "/v1/shadow-runs", map[string]any{"scenario_yaml": shadowYAML}, &posted); code != 202 {
		t.Fatalf("POST = %d", code)
	}
	e.call(shadower, "GET", "/v1/shadow-runs/"+posted.ID+"?wait=20s", nil, &posted)

	id := posted.ID
	for _, tok := range []string{sim, nobody} {
		for _, rt := range []struct{ method, path string }{
			{"POST", "/v1/shadow-runs"}, {"GET", "/v1/shadow-runs"},
			{"GET", "/v1/shadow-runs/" + id}, {"DELETE", "/v1/shadow-runs/" + id},
		} {
			var body any
			if rt.method == "POST" {
				body = map[string]any{"scenario_yaml": shadowYAML}
			}
			if code := e.call(tok, rt.method, rt.path, body, nil); code != http.StatusForbidden {
				t.Errorf("%s %s without the shadow role = %d, want 403", rt.method, rt.path, code)
			}
		}
	}
	// The shadow role does not make a simulator.
	if code := e.call(shadower, "GET", "/v1/simulations", nil, nil); code != 403 {
		t.Errorf("shadow role on /v1/simulations = %d, want 403", code)
	}

	// The simulator reads simulations, and a shadow run is not one.
	for _, path := range []string{"/v1/simulations/" + id, "/v1/simulations/" + id + "/coverage"} {
		if code := e.call(sim, "GET", path, nil, nil); code != http.StatusNotFound {
			t.Errorf("simulator GET %s = %d, want 404", path, code)
		}
		if code := e.call(e.tokenA, "GET", path, nil, nil); code != http.StatusNotFound {
			t.Errorf("admin GET %s = %d, want 404: a shadow id is not a simulation", path, code)
		}
	}
	var list struct{ Simulations []simView }
	if code := e.call(sim, "GET", "/v1/simulations", nil, &list); code != 200 || len(list.Simulations) != 0 {
		t.Errorf("simulator lists %d simulations (%d); a shadow run must not appear", len(list.Simulations), code)
	}
}

func TestShadowRunsRefusals(t *testing.T) {
	e := shadowEnv(t, false, func(o *workflow.Options) { o.MaxActiveSimulations = 1 })
	shadower := e.principal("sam", "shadow")

	post := func(body any, out any) int { return e.call(shadower, "POST", "/v1/shadow-runs", body, out) }
	var errBody struct{ Error string }

	// A scenario without a shadow block is not a shadow run.
	if code := post(map[string]any{"scenario_yaml": pongYAML}, &errBody); code != 400 || !strings.Contains(errBody.Error, "shadow") {
		t.Errorf("no shadow block = %d %q", code, errBody.Error)
	}
	if code := post(map[string]any{}, &errBody); code != 400 {
		t.Errorf("no scenario = %d", code)
	}
	if code := post(map[string]any{"scenario_yaml": shadowYAML, "scenario": map[string]any{}}, &errBody); code != 400 {
		t.Errorf("both forms = %d", code)
	}
	if code := post(map[string]any{"scenario_yaml": "name: [unclosed"}, &errBody); code != 400 {
		t.Errorf("bad yaml = %d", code)
	}
	if code := post(map[string]any{"scenario_yaml": shadowYAML, "instances": []string{"x"}, "window": map[string]any{}}, &errBody); code != 400 {
		t.Errorf("instances and window = %d", code)
	}
	if code := post(map[string]any{"scenario_yaml": shadowYAML, "window": map[string]any{"since": "2026-01-02T00:00:00Z", "until": "2026-01-01T00:00:00Z"}}, &errBody); code != 400 {
		t.Errorf("reversed window = %d", code)
	}
	// A host the tenant has not allowed is refused at POST, with the host named.
	hosted := strings.Replace(shadowYAML, "shadow: {}", "shadow: {hosts: [evil.example.com]}", 1)
	if code := post(map[string]any{"scenario_yaml": hosted}, &errBody); code != 400 || !strings.Contains(errBody.Error, "evil.example.com") {
		t.Errorf("unallowed host = %d %q", code, errBody.Error)
	}
	// An unknown instance of this tenant, and a malformed id, are not found.
	if code := post(map[string]any{"scenario_yaml": shadowYAML, "instances": []string{"00000000-0000-0000-0000-000000000000"}}, nil); code != 404 {
		t.Errorf("unknown instance = %d, want 404", code)
	}

	// No budget: refused, fail closed.
	if err := e.eng.SetShadowBudget(context.Background(), e.tenA.ID, nil); err != nil {
		t.Fatal(err)
	}
	if code := post(map[string]any{"scenario_yaml": shadowYAML}, &errBody); code != 400 || !strings.Contains(errBody.Error, "no shadow budget") {
		t.Errorf("no budget = %d %q", code, errBody.Error)
	}
	budget := int64(1_000_000)
	if err := e.eng.SetShadowBudget(context.Background(), e.tenA.ID, &budget); err != nil {
		t.Fatal(err)
	}

	// The quota: no workers, so the first stays active and the second is 429.
	if code := post(map[string]any{"scenario_yaml": shadowYAML}, nil); code != 202 {
		t.Fatalf("first POST = %d", code)
	}
	if code := post(map[string]any{"scenario_yaml": shadowYAML}, &errBody); code != 429 || !strings.Contains(errBody.Error, "queued or running") {
		t.Errorf("second POST = %d %q, want 429", code, errBody.Error)
	}
	// A simulation counts against the same quota.
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": pongYAML}, nil); code != 429 {
		t.Errorf("simulation while a shadow run is active = %d, want 429", code)
	}
}

func TestSimulationsRefuseAShadowScenario(t *testing.T) {
	e := shadowEnv(t, false, nil)
	var errBody struct{ Error string }
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": shadowYAML}, &errBody); code != 400 ||
		!strings.Contains(errBody.Error, "/v1/shadow-runs") {
		t.Fatalf("POST /v1/simulations with a shadow block = %d %q, want 400 pointing at /v1/shadow-runs", code, errBody.Error)
	}
}

func TestShadowRunsAreTenantScoped(t *testing.T) {
	e := shadowEnv(t, false, nil)
	var posted shadowView
	if code := e.call(e.tokenA, "POST", "/v1/shadow-runs", map[string]any{"scenario_yaml": shadowYAML}, &posted); code != 202 {
		t.Fatalf("POST = %d", code)
	}
	for _, rt := range []struct{ method, path string }{
		{"GET", "/v1/shadow-runs/" + posted.ID}, {"DELETE", "/v1/shadow-runs/" + posted.ID},
	} {
		if code := e.call(e.tokenB, rt.method, rt.path, nil, nil); code != 404 {
			t.Errorf("tenant B %s %s = %d, want 404", rt.method, rt.path, code)
		}
	}
	var list struct {
		ShadowRuns []shadowView `json:"shadow_runs"`
	}
	if code := e.call(e.tokenB, "GET", "/v1/shadow-runs", nil, &list); code != 200 || len(list.ShadowRuns) != 0 {
		t.Errorf("tenant B lists %d shadow runs (%d)", len(list.ShadowRuns), code)
	}
	if code := e.call(e.tokenA, "GET", "/v1/shadow-runs/not-a-uuid", nil, nil); code != 404 {
		t.Errorf("malformed id = %d, want 404", code)
	}
	if code := e.call(e.tokenA, "GET", "/v1/shadow-runs/"+posted.ID+"?wait=bad", nil, nil); code != 400 {
		t.Errorf("bad wait = %d, want 400", code)
	}
}
