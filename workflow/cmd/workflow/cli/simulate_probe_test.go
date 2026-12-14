package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const probeDefJSON = `{"id":"cls","model":"m","system_prompt":"You classify.",` +
	`"pricing":{"input_micros_per_mtok":1000000,"output_micros_per_mtok":1000000}}`

const probeFile = `name: cls_probe
agent: cls
input: "Mueller 100"
model: real
probe: { runs: 10, pass: 8 }
expect:
  status: completed
  answer: { json: { kunde: A } }
`

// modelEndpoint is an OpenAI-wire endpoint whose nth answer is wrong when n
// is listed, with usage so the meter has a price to count (150 micros a call).
func modelEndpoint(t *testing.T, wrong ...int) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(n.Add(1))
		kunde := "A"
		for _, b := range wrong {
			if i == b {
				kunde = "B"
			}
		}
		text := "```javascript\nanswer(JSON.stringify({kunde: \"" + kunde + "\"}))\n```"
		w.Header().Set("Content-Type", "text/event-stream")
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}}}})
		fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\ndata: [DONE]\n\n", chunk)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_MAX_RETRIES", "0")
	return &n
}

func probeDir(t *testing.T) (dir, def string) {
	t.Helper()
	dir = t.TempDir()
	write(t, dir, "probe.yaml", probeFile)
	write(t, dir, "scripted.yaml", "name: scripted\nagent: cls\ninput: x\nllm:\n  - script: answer(\"ok\")\nexpect: { status: completed }\n")
	return dir, write(t, dir, "../cls.json", probeDefJSON)
}

func simProbe(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var o, e bytes.Buffer
	code := cli.Run(context.Background(), append([]string{"simulate"}, args...), &o, &e, cli.Options{})
	return code, o.String(), e.String()
}

// (e) Without --probe a probe is listed and not run, the exit code does not
// count it, and the model is never asked.
func TestSimulateProbeFilesAreListedAndNotRunWithoutProbe(t *testing.T) {
	calls := modelEndpoint(t)
	dir, def := probeDir(t)
	code, stdout, stderr := simProbe(t, "--scenario", dir, "--definition", def)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "1 model probe(s) not run: model probe (pass --probe)") || !strings.Contains(stderr, "probe.yaml") {
		t.Errorf("stderr does not list the probe: %s", stderr)
	}
	var reps []scenario.Report
	if err := json.Unmarshal([]byte(stdout), &reps); err != nil || len(reps) != 1 || reps[0].Scenario != "scripted" {
		t.Errorf("reports: %v %s", err, stdout)
	}
	if calls.Load() != 0 {
		t.Errorf("the model was asked %d times", calls.Load())
	}
	// The probe alone: nothing runs, nothing fails, and stdout is still JSON.
	one := filepath.Join(dir, "probe.yaml")
	code, stdout, _ = simProbe(t, "--scenario", one, "--definition", def)
	if code != 0 || strings.TrimSpace(stdout) != "[]" {
		t.Errorf("a lone probe: exit %d stdout %q", code, stdout)
	}
}

func TestSimulateProbeVerdictsSetTheExitCode(t *testing.T) {
	for name, c := range map[string]struct {
		wrong []int
		extra []string
		code  int
		quote string
	}{
		"met":        {[]int{2, 5}, nil, 0, "cls_probe: 8 of 10 passed (needs 8): met, 0.0015 USD"},
		"missed":     {[]int{1, 2, 3}, nil, 1, "7 of 10 passed (needs 8): missed"},
		"incomplete": {nil, []string{"--max-cost-micros", "600"}, 3, "(needs 8): incomplete"},
	} {
		t.Run(name, func(t *testing.T) {
			calls := modelEndpoint(t, c.wrong...)
			dir, def := probeDir(t)
			args := append([]string{"--scenario", dir, "--definition", def, "--probe", "--max-cost-micros", "100000", "--parallel", "1"}, c.extra...)
			code, stdout, stderr := simProbe(t, args...)
			if code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, stderr)
			}
			if !strings.Contains(stderr, c.quote) {
				t.Errorf("stderr lacks %q:\n%s", c.quote, stderr)
			}
			if name == "incomplete" && calls.Load() != 4 {
				t.Errorf("the model was asked %d times past a 600 cap at 150 a call, want 4", calls.Load())
			}
			var reps []scenario.Report
			if err := json.Unmarshal([]byte(stdout), &reps); err != nil || len(reps) != 2 {
				t.Fatalf("reports: %v %s", err, stdout)
			}
			if p := reps[0].Summary.Probe; p == nil || p.Verdict != name {
				t.Errorf("probe summary = %+v", p)
			}
		})
	}
}

func TestSimulateProbeUsageErrors(t *testing.T) {
	modelEndpoint(t)
	dir, def := probeDir(t)
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no cap":            {[]string{"--probe"}, "--max-cost-micros"},
		"parallel too high": {[]string{"--probe", "--max-cost-micros", "10", "--parallel", "9"}, "--parallel"},
		"runs differ":       {[]string{"--probe", "--max-cost-micros", "100000", "--runs", "3"}, "one source"},
	} {
		code, _, stderr := simProbe(t, append([]string{"--scenario", dir, "--definition", def}, c.args...)...)
		if code != 2 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d: %s", name, code, stderr)
		}
	}
	t.Setenv("OPENAI_API_KEY", "")
	code, _, stderr := simProbe(t, "--scenario", dir, "--definition", def, "--probe", "--max-cost-micros", "10")
	if code != 2 || !strings.Contains(stderr, "OPENAI_API_KEY") {
		t.Errorf("no key: exit %d: %s", code, stderr)
	}
}

// (k) --parallel changes how many runs overlap, not what the report says.
func TestSimulateProbeParallelKeepsTheReportOrder(t *testing.T) {
	dir, def := probeDir(t)
	var reports [2][]scenario.Report
	for i, par := range []string{"1", "4"} {
		modelEndpoint(t)
		code, stdout, stderr := simProbe(t, "--scenario", dir, "--definition", def, "--probe", "--max-cost-micros", "100000", "--parallel", par)
		if code != 0 {
			t.Fatalf("parallel %s: exit %d: %s", par, code, stderr)
		}
		if err := json.Unmarshal([]byte(stdout), &reports[i]); err != nil {
			t.Fatal(err)
		}
		for j, r := range reports[i][0].Runs {
			if r.Run != j+1 {
				t.Errorf("parallel %s: position %d holds run %d", par, j, r.Run)
			}
		}
	}
	a, b := reports[0][0].Summary, reports[1][0].Summary
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if !bytes.Equal(ja, jb) {
		t.Errorf("summaries differ: %s vs %s", ja, jb)
	}
}

// Every refusal that needs no model comes before the first probe spends: a
// priced probe next to an unpriced one asks nobody anything.
func TestSimulateProbeRefusesAnUnpricedProbeBeforeAnyCall(t *testing.T) {
	calls := modelEndpoint(t)
	dir := t.TempDir()
	write(t, dir, "a_priced.yaml", probeFile)
	write(t, dir, "b_unpriced.yaml", strings.Replace(strings.Replace(probeFile, "agent: cls", "agent: free", 1), "name: cls_probe", "name: free_probe", 1))
	if err := os.Mkdir(filepath.Join(dir, "defs"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "defs/cls.json", probeDefJSON)
	write(t, dir, "defs/free.json", `{"id":"free","model":"m","system_prompt":"x"}`)
	code, _, stderr := simProbe(t, "--scenario", dir, "--definitions", filepath.Join(dir, "defs"), "--probe", "--max-cost-micros", "100000")
	if code != 2 || !strings.Contains(stderr, "no pricing") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if calls.Load() != 0 {
		t.Errorf("the model was asked %d times before the refusal", calls.Load())
	}
}
