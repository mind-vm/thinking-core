package api_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func leadWorkerEnv(t *testing.T, workers bool) *env {
	t.Helper()
	e := newEnvWith(t, func(o *workflow.Options) {
		caps, effects := host.New(host.Backend{})
		for n, c := range caps {
			o.Capabilities[n] = c
		}
		o.Effects = effects
	}, workers, 0)
	putLead(t, e)
	return e
}

// Several scenarios each exercise a branch; their merged coverage is what
// CoverageOf says of all their reports, and only runs of the same code merge.
func TestSimulationsCoverageMergesSameSnapshot(t *testing.T) {
	e := leadWorkerEnv(t, true)
	ids := []string{
		runCoverageSimulation(t, e, "unter_limit.yaml", 1),
		runCoverageSimulation(t, e, "ueber_limit_abgelehnt.yaml", 1),
		runCoverageSimulation(t, e, "unter_limit.yaml", 2),
	}

	var got flowstate.State
	if code := e.call(e.tokenA, "GET", "/v1/simulations/coverage?ids="+strings.Join(ids, ","), nil, &got); code != http.StatusOK {
		t.Fatalf("coverage = %d", code)
	}
	var reports []*scenario.Report
	for _, id := range ids {
		rec, err := e.eng.Simulation(t.Context(), e.tenA.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		reports = append(reports, rec.Result)
	}
	def, err := e.eng.GetDefinition(t.Context(), e.tenA.ID, "rechnungsfreigabe", 0)
	if err != nil {
		t.Fatal(err)
	}
	agents := map[string]workflow.Definition{}
	for n := range def.Agents {
		agents[n], err = e.eng.GetDefinition(t.Context(), e.tenA.ID, n, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	// The effects name which calls the diagram draws as effects, so the
	// reference needs the same ones the engine has.
	_, effects := host.New(host.Backend{})
	want, err := workflow.CoverageOf(workflow.Options{Effects: effects}, def, agents, reports)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged coverage differs from CoverageOf:\napi:  %+v\nwant: %+v", got, want)
	}

	// The literal path is not read as {id}: with no ids it is this route's own
	// 400, where {id} would have said 404 for a name that is no uuid.
	var body map[string]any
	if code := e.call(e.tokenA, "GET", "/v1/simulations/coverage", nil, &body); code != http.StatusBadRequest {
		t.Errorf("coverage without ids = %d %v, want 400 from this route", code, body)
	}

	t.Run("mixed snapshots name the odd id", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(leadDir, "workflow.js"))
		if err != nil {
			t.Fatal(err)
		}
		var put map[string]any
		if code := e.call(e.tokenA, "PUT", "/v1/definitions/rechnungsfreigabe", map[string]any{
			"kind": "workflow", "agents": []string{"klassifizieren", "anschreiben"}, "code": string(raw) + "\n// changed\n"}, &put); code != http.StatusCreated {
			t.Fatalf("could not publish a second version: %d %v", code, put)
		}
		odd := runCoverageSimulation(t, e, "unter_limit.yaml", 1)
		var body map[string]any
		code := e.call(e.tokenA, "GET", "/v1/simulations/coverage?ids="+ids[0]+","+odd, nil, &body)
		if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body), odd) {
			t.Errorf("mixed = %d %v, want 400 naming %s", code, body, odd)
		}
	})

	t.Run("too many ids", func(t *testing.T) {
		many := make([]string, 51)
		for i := range many {
			many[i] = ids[0]
		}
		var body map[string]any
		if code := e.call(e.tokenA, "GET", "/v1/simulations/coverage?ids="+strings.Join(many, ","), nil, &body); code != http.StatusBadRequest {
			t.Errorf("51 ids = %d, want 400", code)
		}
	})

	t.Run("guards", func(t *testing.T) {
		var body map[string]any
		if code := e.call(e.principal("viewer", "finance"), "GET", "/v1/simulations/coverage?ids="+ids[0], nil, &body); code != http.StatusForbidden {
			t.Errorf("without the simulator role = %d, want 403", code)
		}
		if code := e.call(e.tokenB, "GET", "/v1/simulations/coverage?ids="+ids[0], nil, &body); code != http.StatusNotFound {
			t.Errorf("other tenant = %d, want 404", code)
		}
	})
}

// A shadow report holds production data, and a simulation nobody has worked
// has no runs: neither may be merged.
func TestSimulationsCoverageRefusals(t *testing.T) {
	e := leadWorkerEnv(t, false)
	yaml, err := os.ReadFile(filepath.Join(leadDir, "scenarios", "unter_limit.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var sim simView
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": string(yaml)}, &sim); code != http.StatusAccepted {
		t.Fatalf("POST = %d", code)
	}
	var body map[string]any
	if code := e.call(e.tokenA, "GET", "/v1/simulations/coverage?ids="+sim.ID, nil, &body); code != http.StatusConflict {
		t.Errorf("queued = %d %v, want 409", code, body)
	}

	var shadow string
	if err := e.pool.QueryRow(t.Context(),
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind, hosts)
		 SELECT tenant_id, created_by, scenario, definition, policy, runs, 'done', 'shadow', hosts FROM simulations WHERE id = $1 RETURNING id::text`, sim.ID).Scan(&shadow); err != nil {
		t.Fatal(err)
	}
	if code := e.call(e.tokenA, "GET", "/v1/simulations/coverage?ids="+shadow, nil, &body); code != http.StatusNotFound {
		t.Errorf("shadow id = %d %v, want 404", code, body)
	}
}
