package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

func runCoverageSimulation(t *testing.T, e *env, scenarioFile string, runs int) string {
	t.Helper()
	yaml, err := os.ReadFile(filepath.Join(leadDir, "scenarios", scenarioFile))
	if err != nil {
		t.Fatal(err)
	}
	var sim simView
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": string(yaml), "runs": runs}, &sim); code != http.StatusAccepted {
		t.Fatalf("POST = %d %+v", code, sim)
	}
	if code := e.call(e.tokenA, "GET", "/v1/simulations/"+sim.ID+"?wait=30s", nil, &sim); code != 200 || sim.Status != "done" {
		t.Fatalf("GET = %d %+v", code, sim)
	}
	return sim.ID
}

// The database's coverage and the CLI's of the same scenario are one picture:
// both go through workflow.CoverageOf, over the same stored code.
func TestSimulationCoverageEqualsTheCLI(t *testing.T) {
	e := newEnvWith(t, func(o *workflow.Options) {
		caps, effects := host.New(host.Backend{})
		for n, c := range caps {
			o.Capabilities[n] = c
		}
		o.Effects = effects
	}, true, 0)
	putLead(t, e)

	for _, file := range []string{"unter_limit.yaml", "ueber_limit_abgelehnt.yaml"} {
		id := runCoverageSimulation(t, e, file, 2)
		var api flowstate.State
		if code := e.call(e.tokenA, "GET", "/v1/simulations/"+id+"/coverage", nil, &api); code != 200 {
			t.Fatalf("%s: coverage = %d", file, code)
		}

		caps, effects := host.New(host.Backend{})
		out := filepath.Join(t.TempDir(), "c.json")
		var stdout, stderr bytes.Buffer
		if c := cli.Run(context.Background(), []string{"simulate", "--definitions", leadDir, "--scenario", filepath.Join(leadDir, "scenarios", file), "--runs", "2", "--coverage", out},
			&stdout, &stderr, cli.Options{Capabilities: caps, Effects: effects}); c != 0 {
			t.Fatalf("simulate exited %d:\n%s", c, stderr.String())
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		var cl flowstate.State
		if err := json.Unmarshal(raw, &cl); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(api, cl) {
			t.Errorf("%s: API and CLI differ:\napi: %+v\ncli: %+v", file, api, cl)
		}
		if api.CodeHash == "" || api.Nodes["/agent:klassifizieren"].Badge != "2×" {
			t.Errorf("%s: coverage = %+v", file, api)
		}
	}

	t.Run("refusals", func(t *testing.T) {
		id := runCoverageSimulation(t, e, "unter_limit.yaml", 1)
		var body map[string]any
		if code := e.call(e.tokenA, "GET", "/v1/simulations/00000000-0000-0000-0000-000000000000/coverage", nil, &body); code != 404 {
			t.Errorf("unknown = %d", code)
		}
		if code := e.call(e.tokenB, "GET", "/v1/simulations/"+id+"/coverage", nil, &body); code != 404 {
			t.Errorf("other tenant = %d, want 404", code)
		}
	})
}

// A simulation of an agent has no diagram: 400, not an empty picture.
func TestSimulationCoverageOfAnAgentIsRefused(t *testing.T) {
	e := newEnv(t, true, 0)
	e.define(e.tokenA, "d", "countWrite")
	var sim simView
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": pongYAML}, &sim); code != http.StatusAccepted {
		t.Fatalf("POST = %d", code)
	}
	e.call(e.tokenA, "GET", "/v1/simulations/"+sim.ID+"?wait=15s", nil, &sim)
	var body map[string]any
	if code := e.call(e.tokenA, "GET", "/v1/simulations/"+sim.ID+"/coverage", nil, &body); code != http.StatusBadRequest {
		t.Fatalf("coverage of an agent simulation = %d %v, want 400", code, body)
	}
}

// A simulation nobody has worked yet has no runs to count, and a principal
// without the simulator role may not read what simulations show.
func TestSimulationCoverageGates(t *testing.T) {
	e := newEnvWith(t, func(o *workflow.Options) {
		caps, effects := host.New(host.Backend{})
		for n, c := range caps {
			o.Capabilities[n] = c
		}
		o.Effects = effects
	}, false, 0)
	putLead(t, e)
	yaml, err := os.ReadFile(filepath.Join(leadDir, "scenarios", "unter_limit.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var sim simView
	if code := e.call(e.tokenA, "POST", "/v1/simulations", map[string]any{"scenario_yaml": string(yaml)}, &sim); code != http.StatusAccepted {
		t.Fatalf("POST = %d", code)
	}
	var body map[string]any
	// No workers: the simulation stays queued.
	if code := e.call(e.tokenA, "GET", "/v1/simulations/"+sim.ID+"/coverage", nil, &body); code != http.StatusConflict {
		t.Errorf("coverage of a queued simulation = %d %v, want 409", code, body)
	}
	other := e.principal("viewer", "finance")
	if code := e.call(other, "GET", "/v1/simulations/"+sim.ID+"/coverage", nil, &body); code != http.StatusForbidden {
		t.Errorf("coverage without the simulator role = %d, want 403", code)
	}
}
