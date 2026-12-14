package api_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
)

const replayYAML = "name: rp\nworkflow: wf\nreplay: {}\n"

type replayView struct {
	simView
	Sources   int    `json:"sources"`
	ExpiresAt string `json:"expires_at"`
	Result    *struct {
		Runs []struct {
			Status string `json:"status"`
			Source *struct {
				InstanceID string `json:"instance_id"`
			} `json:"source"`
			Replay *struct {
				Recorded   int `json:"recorded"`
				Answered   int `json:"answered"`
				Divergence *struct {
					Index int `json:"index"`
				} `json:"divergence"`
			} `json:"replay"`
			Diff *struct {
				CallsSame bool `json:"calls_same"`
			} `json:"diff"`
		} `json:"runs"`
	} `json:"result"`
}

// replayEnv is a stack with a workflow wf that has ended once.
func replayEnv(t *testing.T, workers bool, tune func(*workflow.Options)) (*env, string) {
	t.Helper()
	e := newEnvWith(t, tune, workers, 0)
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/wf", map[string]any{"kind": "workflow", "code": `return {ok: true};`}, nil); code != http.StatusCreated {
		t.Fatalf("PUT definition = %d", code)
	}
	if !workers {
		return e, ""
	}
	var ag agentView
	if code := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "wf", "input": map[string]any{}}, &ag); code != http.StatusCreated {
		t.Fatalf("start = %d", code)
	}
	e.waitStatus(e.tokenA, ag.ID, "completed")
	return e, ag.ID
}

func TestReplaysPostAndGet(t *testing.T) {
	e, src := replayEnv(t, true, nil)
	replayer := e.principal("rita", "replay")

	var posted replayView
	body := map[string]any{"scenario_yaml": replayYAML, "instances": []string{src}}
	if code := e.call(replayer, "POST", "/v1/replays", body, &posted); code != http.StatusAccepted {
		t.Fatalf("POST = %d %+v", code, posted)
	}
	if posted.ID == "" || posted.Runs != 1 || posted.Sources != 1 || posted.CreatedBy != "rita" || posted.ExpiresAt == "" {
		t.Fatalf("posted shape = %+v", posted)
	}

	var got replayView
	if code := e.call(replayer, "GET", "/v1/replays/"+posted.ID+"?wait=20s", nil, &got); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	if got.Status != "done" || got.Result == nil || len(got.Result.Runs) != 1 {
		t.Fatalf("after wait: %+v", got)
	}
	run := got.Result.Runs[0]
	if run.Source == nil || run.Source.InstanceID != src || run.Replay == nil || run.Replay.Divergence != nil || run.Diff == nil || !run.Diff.CallsSame {
		t.Fatalf("run = %+v, want source, a replay that followed the record, and a diff", run)
	}

	// A shadow holder may replay too; the tenant token lists, newest first, without reports.
	var list struct {
		Replays []replayView `json:"replays"`
	}
	if code := e.call(e.principal("sam", "shadow"), "GET", "/v1/replays", nil, &list); code != 200 || len(list.Replays) != 1 ||
		list.Replays[0].ID != posted.ID || list.Replays[0].Result != nil {
		t.Fatalf("list = %d %+v", code, list)
	}

	// A window takes the newest ended instances.
	win := map[string]any{"scenario_yaml": replayYAML, "window": map[string]any{"since": "2020-01-01T00:00:00Z", "until": "2099-01-01T00:00:00Z", "limit": 5}}
	var byWindow replayView
	if code := e.call(e.tokenA, "POST", "/v1/replays", win, &byWindow); code != 202 || byWindow.Sources != 1 {
		t.Fatalf("window POST = %d %+v", code, byWindow)
	}

	if code := e.call(replayer, "DELETE", "/v1/replays/"+posted.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204", code)
	}
	if code := e.call(replayer, "GET", "/v1/replays/"+posted.ID, nil, nil); code != 404 {
		t.Fatalf("GET after DELETE = %d, want 404", code)
	}
	if code := e.call(replayer, "DELETE", "/v1/replays/"+posted.ID, nil, nil); code != 404 {
		t.Fatalf("second DELETE = %d, want 404", code)
	}
}

// A replay holds what production was told and answered, and the simulator role
// is the authoring assistant's: every replay route refuses it, and the
// simulation and shadow routes do not show a replay.
func TestReplaysAreNotForTheSimulator(t *testing.T) {
	e, src := replayEnv(t, true, nil)
	sim := e.principal("sim", "simulator")
	nobody := e.principal("nobody")
	replayer := e.principal("rita", "replay")

	var posted replayView
	if code := e.call(replayer, "POST", "/v1/replays", map[string]any{"scenario_yaml": replayYAML, "instances": []string{src}}, &posted); code != 202 {
		t.Fatalf("POST = %d", code)
	}
	e.call(replayer, "GET", "/v1/replays/"+posted.ID+"?wait=20s", nil, &posted)
	id := posted.ID

	for _, tok := range []string{sim, nobody} {
		for _, rt := range []struct{ method, path string }{
			{"POST", "/v1/replays"}, {"GET", "/v1/replays"},
			{"GET", "/v1/replays/" + id}, {"DELETE", "/v1/replays/" + id},
			{"GET", "/v1/replays/" + id + "/runs/1/case"},
		} {
			var body any
			if rt.method == "POST" {
				body = map[string]any{"scenario_yaml": replayYAML, "instances": []string{src}}
			}
			if code := e.call(tok, rt.method, rt.path, body, nil); code != http.StatusForbidden {
				t.Errorf("%s %s without the replay role = %d, want 403", rt.method, rt.path, code)
			}
		}
	}
	// The replay role does not make a simulator or a shadow reader.
	for _, path := range []string{"/v1/simulations", "/v1/shadow-runs"} {
		if code := e.call(replayer, "GET", path, nil, nil); code != 403 {
			t.Errorf("replay role on %s = %d, want 403", path, code)
		}
	}

	// A replay is not a simulation or a shadow run, for anyone.
	for _, path := range []string{"/v1/simulations/" + id, "/v1/simulations/" + id + "/coverage"} {
		for _, tok := range []string{sim, e.tokenA} {
			if code := e.call(tok, "GET", path, nil, nil); code != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404", path, code)
			}
		}
	}
	for _, tok := range []string{e.principal("sam", "shadow"), e.tokenA} {
		for _, method := range []string{"GET", "DELETE"} {
			if code := e.call(tok, method, "/v1/shadow-runs/"+id, nil, nil); code != http.StatusNotFound {
				t.Errorf("%s /v1/shadow-runs/<replay> = %d, want 404", method, code)
			}
		}
	}
	var list struct{ Simulations []simView }
	if code := e.call(sim, "GET", "/v1/simulations", nil, &list); code != 200 || len(list.Simulations) != 0 {
		t.Errorf("simulator lists %d simulations (%d); a replay must not appear", len(list.Simulations), code)
	}
	var shadows struct {
		ShadowRuns []shadowView `json:"shadow_runs"`
	}
	if code := e.call(e.tokenA, "GET", "/v1/shadow-runs", nil, &shadows); code != 200 || len(shadows.ShadowRuns) != 0 {
		t.Errorf("shadow list holds %d (%d); a replay must not appear", len(shadows.ShadowRuns), code)
	}
}

// The guard is the first line; the engine refuses the same actors on its own,
// so a route added later without the guard still hands out nothing.
func TestReplayEngineRefusesWithoutTheGuard(t *testing.T) {
	e, _ := replayEnv(t, false, nil)
	ctx := context.Background()
	for _, actor := range []workflow.Actor{{Name: "sim", Roles: []string{"simulator"}}, {Name: "nobody"}} {
		id := "00000000-0000-0000-0000-000000000000"
		if _, err := e.eng.ReplayRun(ctx, e.tenA.ID, actor, id); !isForbidden(err) {
			t.Errorf("ReplayRun as %s: %v, want ErrForbidden", actor.Name, err)
		}
		if _, err := e.eng.Replays(ctx, e.tenA.ID, actor, 0); !isForbidden(err) {
			t.Errorf("Replays as %s: %v, want ErrForbidden", actor.Name, err)
		}
		if err := e.eng.DeleteReplay(ctx, e.tenA.ID, actor, id); !isForbidden(err) {
			t.Errorf("DeleteReplay as %s: %v, want ErrForbidden", actor.Name, err)
		}
		if _, err := e.eng.StartReplay(ctx, e.tenA.ID, actor, workflow.ReplayRequest{}); !isForbidden(err) {
			t.Errorf("StartReplay as %s: %v, want ErrForbidden", actor.Name, err)
		}
		if _, err := e.eng.ReplayCase(ctx, e.tenA.ID, actor, id, 1); !isForbidden(err) {
			t.Errorf("ReplayCase as %s: %v, want ErrForbidden", actor.Name, err)
		}
	}
}

func isForbidden(err error) bool {
	return err != nil && strings.Contains(err.Error(), workflow.ErrForbidden.Error())
}

func TestReplaysRefusals(t *testing.T) {
	e, src := replayEnv(t, true, func(o *workflow.Options) { o.MaxActiveSimulations = 1 })
	replayer := e.principal("rita", "replay")
	post := func(body any, out any) int { return e.call(replayer, "POST", "/v1/replays", body, out) }
	var errBody struct{ Error string }

	if code := post(map[string]any{"scenario_yaml": "name: x\nworkflow: wf\n", "instances": []string{src}}, &errBody); code != 400 || !strings.Contains(errBody.Error, "replay") {
		t.Errorf("no replay block = %d %q", code, errBody.Error)
	}
	if code := post(map[string]any{}, &errBody); code != 400 {
		t.Errorf("no scenario = %d", code)
	}
	if code := post(map[string]any{"scenario_yaml": replayYAML}, &errBody); code != 400 || !strings.Contains(errBody.Error, "instances or a window") {
		t.Errorf("no source = %d %q", code, errBody.Error)
	}
	if code := post(map[string]any{"scenario_yaml": replayYAML, "instances": []string{src}, "window": map[string]any{}}, &errBody); code != 400 {
		t.Errorf("instances and window = %d", code)
	}
	if code := post(map[string]any{"scenario_yaml": replayYAML, "instances": []string{"00000000-0000-0000-0000-000000000000"}}, nil); code != 404 {
		t.Errorf("unknown instance = %d, want 404", code)
	}
	if code := e.call(e.tokenA, "GET", "/v1/replays/not-a-uuid", nil, nil); code != 404 {
		t.Errorf("malformed id = %d, want 404", code)
	}
	if code := e.call(e.tokenA, "GET", "/v1/replays/00000000-0000-0000-0000-000000000000?wait=bad", nil, nil); code != 400 {
		t.Errorf("bad wait = %d, want 400", code)
	}
	if code := e.call(e.tokenA, "GET", "/v1/replays?limit=x", nil, nil); code != 400 {
		t.Errorf("bad limit = %d, want 400", code)
	}

	// A replay block sent to the other two kinds is a pointer, not a run.
	for _, path := range []string{"/v1/simulations", "/v1/shadow-runs"} {
		tok := e.tokenA
		if code := e.call(tok, "POST", path, map[string]any{"scenario_yaml": replayYAML}, &errBody); code != 400 || !strings.Contains(errBody.Error, "/v1/replays") {
			t.Errorf("POST %s with a replay block = %d %q, want 400 pointing at /v1/replays", path, code, errBody.Error)
		}
	}

	// The quota is shared with simulations: a row that is still queued fills it.
	if _, err := e.pool.Exec(context.Background(),
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind)
		 VALUES ($1, 'x', '{}', '{}', '{}', 1, 'queued', 'scenario')`, e.tenA.ID); err != nil {
		t.Fatal(err)
	}
	if code := post(map[string]any{"scenario_yaml": replayYAML, "instances": []string{src}}, &errBody); code != 429 || !strings.Contains(errBody.Error, "queued or running") {
		t.Errorf("POST over the quota = %d %q, want 429", code, errBody.Error)
	}
}

func TestReplaysAreTenantScoped(t *testing.T) {
	e, src := replayEnv(t, true, nil)
	var posted replayView
	if code := e.call(e.tokenA, "POST", "/v1/replays", map[string]any{"scenario_yaml": replayYAML, "instances": []string{src}}, &posted); code != 202 {
		t.Fatalf("POST = %d", code)
	}
	for _, method := range []string{"GET", "DELETE"} {
		if code := e.call(e.tokenB, method, "/v1/replays/"+posted.ID, nil, nil); code != 404 {
			t.Errorf("tenant B %s = %d, want 404", method, code)
		}
	}
	var list struct {
		Replays []replayView `json:"replays"`
	}
	if code := e.call(e.tokenB, "GET", "/v1/replays", nil, &list); code != 200 || len(list.Replays) != 0 {
		t.Errorf("tenant B lists %d replays (%d)", len(list.Replays), code)
	}
}

// get is a GET whose body is the text it is, for a route that is not JSON.
func (e *env) get(token, path string) (int, string, string) {
	e.t.Helper()
	req, err := http.NewRequest("GET", e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
}

// A replay run is exported as the scenario file it is: text/yaml, never
// cached, for the roles that may read the replay and nobody else.
func TestReplayCaseRoute(t *testing.T) {
	e, src := replayEnv(t, true, nil)
	replayer := e.principal("rita", "replay")
	var posted replayView
	if code := e.call(replayer, "POST", "/v1/replays", map[string]any{"scenario_yaml": replayYAML, "instances": []string{src}}, &posted); code != 202 {
		t.Fatalf("POST = %d", code)
	}
	e.call(replayer, "GET", "/v1/replays/"+posted.ID+"?wait=20s", nil, &posted)
	path := "/v1/replays/" + posted.ID + "/runs/1/case"

	for _, tok := range []string{replayer, e.principal("sam", "shadow"), e.tokenA} {
		code, ct, body := e.get(tok, path)
		if code != 200 || !strings.HasPrefix(ct, "text/yaml") {
			t.Fatalf("GET case = %d %q, want 200 text/yaml\n%s", code, ct, body)
		}
		if !strings.Contains(body, "production data") || !strings.Contains(body, "name: case-"+src[:8]) {
			t.Errorf("case = %s", body)
		}
	}
	for _, tok := range []string{e.principal("sim", "simulator"), e.principal("nobody")} {
		if code, _, _ := e.get(tok, path); code != http.StatusForbidden {
			t.Errorf("GET case without the role = %d, want 403", code)
		}
	}
	for _, p := range []string{"/runs/0/case", "/runs/2/case", "/runs/x/case"} {
		if code, _, _ := e.get(replayer, "/v1/replays/"+posted.ID+p); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}
	if code, _, _ := e.get(e.tokenB, path); code != http.StatusNotFound {
		t.Errorf("tenant B = %d, want 404", code)
	}
	if code, _, _ := e.get(replayer, "/v1/replays/not-a-uuid/runs/1/case"); code != http.StatusNotFound {
		t.Errorf("malformed id = %d, want 404", code)
	}
}
