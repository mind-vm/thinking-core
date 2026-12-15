package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
)

const leadDir = "../examples/rechnungsfreigabe"

// putLead publishes the lead example as the CLI does: the two agents, then the
// workflow with its code read from workflow.js.
func putLead(t *testing.T, e *env) {
	t.Helper()
	for _, n := range []string{"klassifizieren", "anschreiben", "rechnungsfreigabe"} {
		raw, err := os.ReadFile(filepath.Join(leadDir, n+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var def map[string]any
		if err := json.Unmarshal(raw, &def); err != nil {
			t.Fatal(err)
		}
		delete(def, "id")
		// A map re-marshals its keys sorted; the schema's own order is what
		// the Blueprint's pins follow, so it goes through as written.
		var schema struct {
			Output json.RawMessage `json:"output_schema"`
		}
		_ = json.Unmarshal(raw, &schema)
		if len(schema.Output) > 0 {
			def["output_schema"] = schema.Output
		}
		if f, ok := def["code_file"].(string); ok {
			code, err := os.ReadFile(filepath.Join(leadDir, f))
			if err != nil {
				t.Fatal(err)
			}
			delete(def, "code_file")
			def["code"] = string(code)
		}
		if refs, ok := def["agents"].([]any); ok {
			names := make([]string, len(refs))
			for i, r := range refs {
				names[i] = r.(string)
			}
			def["agents"] = names
		}
		var out map[string]any
		if code := e.call(e.tokenA, "PUT", "/v1/definitions/"+n, def, &out); code != http.StatusCreated {
			t.Fatalf("PUT %s = %d %v", n, code, out)
		}
	}
}

func leadEnv(t *testing.T) *env {
	return newEnvWith(t, func(o *workflow.Options) {
		caps, effects := host.New(host.Backend{})
		for n, c := range caps {
			o.Capabilities[n] = c
		}
		o.Effects = effects
	}, false, 0)
}

// The API serves what the generator's golden holds: the same bytes, once the
// version-bound meta is the one of this database.
func TestDiagramOverHTTP(t *testing.T) {
	e := leadEnv(t)
	putLead(t, e)

	var env diagram.Envelope
	if code := e.call(e.tokenA, "GET", "/v1/workflows/rechnungsfreigabe/diagram", nil, &env); code != http.StatusOK {
		t.Fatalf("GET diagram = %d", code)
	}
	var stored struct {
		CodeHash string `json:"code_hash"`
		Code     string
	}
	e.call(e.tokenA, "GET", "/v1/definitions/rechnungsfreigabe", nil, &stored)
	if env.Meta.CodeHash != stored.CodeHash || env.Meta.CodeHash != workflow.CodeHash(stored.Code) {
		t.Errorf("meta code_hash %q, stored %q, CodeHash(code) %q", env.Meta.CodeHash, stored.CodeHash, workflow.CodeHash(stored.Code))
	}
	if env.Meta.Workflow != "rechnungsfreigabe" || env.Meta.Version != 1 || env.Meta.DiagramVersion != diagram.DiagramVersion {
		t.Errorf("meta = %+v", env.Meta)
	}

	golden, err := os.ReadFile("../diagram/testdata/rechnungsfreigabe.envelope.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want diagram.Envelope
	if err := json.Unmarshal(golden, &want); err != nil {
		t.Fatal(err)
	}
	// The generator's golden runs with descriptions made up for its own
	// options; the API reads them from the pinned agent definitions, which is
	// the point, so the golden is given the ones the example ships. The code,
	// and with it the hash, is the same file.
	for _, n := range want.Diagram.Nodes {
		if n.Type != "agent" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(leadDir, n.Data["agent"].(string)+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var def struct{ Description string }
		_ = json.Unmarshal(raw, &def)
		n.Data["description"] = def.Description
	}
	if !reflect.DeepEqual(env, want) {
		got, _ := json.MarshalIndent(env, "", "  ")
		t.Fatalf("diagram differs from the golden:\n%s", got)
	}

	// Version 1 explicitly is the same diagram.
	var v1 diagram.Envelope
	if code := e.call(e.tokenA, "GET", "/v1/workflows/rechnungsfreigabe/diagram?version=1", nil, &v1); code != http.StatusOK || !reflect.DeepEqual(v1, env) {
		t.Errorf("?version=1 = %d, equal=%v", code, reflect.DeepEqual(v1, env))
	}
}

func TestDiagramMermaidOverHTTP(t *testing.T) {
	e := leadEnv(t)
	putLead(t, e)
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/workflows/rechnungsfreigabe/diagram?format=mermaid", nil)
	req.Header.Set("Authorization", "Bearer "+e.tokenA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	want, err := os.ReadFile("../diagram/testdata/rechnungsfreigabe.mmd.golden")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") || string(body) != string(want) {
		t.Fatalf("mermaid = %d %q\n%s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
}

func TestDiagramRefusals(t *testing.T) {
	e := leadEnv(t)
	putLead(t, e)
	for _, tc := range []struct {
		name, token, path string
		want              int
		msg               string
	}{
		{"unknown", e.tokenA, "/v1/workflows/nobody/diagram", http.StatusNotFound, ""},
		{"unknown version", e.tokenA, "/v1/workflows/rechnungsfreigabe/diagram?version=9", http.StatusNotFound, ""},
		{"an agent", e.tokenA, "/v1/workflows/klassifizieren/diagram", http.StatusBadRequest, "definition klassifizieren is an agent, not a workflow"},
		{"another tenant", e.tokenB, "/v1/workflows/rechnungsfreigabe/diagram", http.StatusNotFound, ""},
		{"bad version", e.tokenA, "/v1/workflows/rechnungsfreigabe/diagram?version=x", http.StatusBadRequest, ""},
		{"bad format", e.tokenA, "/v1/workflows/rechnungsfreigabe/diagram?format=svg", http.StatusBadRequest, ""},
		{"no token", "", "/v1/workflows/rechnungsfreigabe/diagram", http.StatusUnauthorized, ""},
	} {
		var out map[string]string
		if code := e.call(tc.token, "GET", tc.path, nil, &out); code != tc.want || !strings.Contains(out["error"], tc.msg) {
			t.Errorf("%s = %d %v, want %d containing %q", tc.name, code, out, tc.want, tc.msg)
		}
	}
}

// A diagram is drawn without building any capability: one whose Build panics
// or blocks must not touch the request, and the functions it would bind (an
// AlwaysOn one, a dotted one) are found in the script.
func TestDiagramBuildsNoCapability(t *testing.T) {
	built := make(chan struct{}, 1)
	boom := agentloop.Capability{Name: "boom", AlwaysOn: true, Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
		built <- struct{}{}
		panic("a diagram must not build capabilities")
	}}
	e := newEnvWith(t, func(o *workflow.Options) { o.Capabilities["boom"] = boom }, false, 0)
	var out map[string]any
	code := `const a = crm.lookup(input.id);
const b = alwaysOnFn(a);
return { b };`
	if c := e.call(e.tokenA, "PUT", "/v1/definitions/wf", map[string]any{"kind": "workflow", "code": code, "packs": []string{"boom"}}, &out); c != http.StatusCreated {
		t.Fatalf("PUT = %d %v", c, out)
	}
	var env diagram.Envelope
	if c := e.call(e.tokenA, "GET", "/v1/workflows/wf/diagram", nil, &env); c != http.StatusOK {
		t.Fatalf("GET = %d", c)
	}
	var ids []string
	for _, n := range env.Diagram.Nodes {
		ids = append(ids, n.ID)
	}
	if want := "/code:crm.lookup,/code:alwaysOnFn,/end:1"; strings.Join(ids, ",") != want {
		t.Errorf("nodes = %v, want %s", ids, want)
	}
	select {
	case <-built:
		t.Error("a capability was built to draw the diagram")
	default:
	}

	// What the caller gets is its own: writing into it does not reach the
	// next reader through the cache.
	first, err := e.eng.Diagram(context.Background(), e.tenA.ID, "wf", 0)
	if err != nil {
		t.Fatal(err)
	}
	first.Diagram.Nodes[0].Data["label"] = "changed"
	first.Diagram.Nodes = first.Diagram.Nodes[:1]
	second, err := e.eng.Diagram(context.Background(), e.tenA.ID, "wf", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Diagram.Nodes) != 3 || second.Diagram.Nodes[0].Data["label"] == "changed" {
		t.Errorf("the cache was written through: %+v", second.Diagram.Nodes[0])
	}
}

// fieldsOf lists every inline field of a Blueprint as "node pin=initial".
func fieldsOf(bp diagram.Blueprint) []string {
	var out []string
	for _, n := range bp.Nodes {
		for _, f := range n.Data.Fields {
			out = append(out, fmt.Sprintf("%s %s=%v", n.ID, f.Pin, f.Initial))
		}
	}
	return out
}

// The Blueprint over HTTP: the envelope carries blueprint_version, the lead
// example's four editable values are its fields, and the pins of the agent
// node come from the pinned version's output_schema (the engine, not the
// generator's caller, is what reads it).
func TestBlueprintOverHTTP(t *testing.T) {
	e := leadEnv(t)
	putLead(t, e)

	var env diagram.BlueprintEnvelope
	if code := e.call(e.tokenA, "GET", "/v1/workflows/rechnungsfreigabe/diagram?format=blueprint", nil, &env); code != http.StatusOK {
		t.Fatalf("GET blueprint = %d", code)
	}
	if env.Meta.BlueprintVersion != 1 || env.Meta.DiagramVersion != diagram.DiagramVersion ||
		env.Meta.Workflow != "rechnungsfreigabe" || env.Meta.Version != 1 || env.Meta.CodeHash == "" {
		t.Errorf("meta = %+v", env.Meta)
	}
	wantFields := []string{
		"#const:LIMIT v=10000",
		"#zahlung/wait:signal zahlungseingang#timeout a:1=30d",
		"prüfung/approval:finance a:ttl=2d",
		"rechnung/fork:1 a:timeout=10m",
	}
	got := fieldsOf(env.Blueprint)
	sort.Strings(got)
	if !reflect.DeepEqual(got, wantFields) {
		t.Errorf("fields = %q, want %q", got, wantFields)
	}

	// The klassifizieren node's output pins are the schema's, in its order.
	var pins []string
	for _, n := range env.Blueprint.Nodes {
		if n.ID == "/agent:klassifizieren" {
			for _, p := range n.Data.Pins {
				if p.Kind == "source" && strings.HasPrefix(p.ID, "v:") {
					pins = append(pins, p.ID)
				}
			}
		}
	}
	if strings.Join(pins, ",") != "v:kunde,v:betrag,v:email,v:" {
		t.Errorf("klassifizieren output pins = %v", pins)
	}

	// The explicit version is the same Blueprint; an unknown format names all three values.
	var v1 diagram.BlueprintEnvelope
	if code := e.call(e.tokenA, "GET", "/v1/workflows/rechnungsfreigabe/diagram?format=blueprint&version=1", nil, &v1); code != http.StatusOK || !reflect.DeepEqual(v1, env) {
		t.Errorf("?version=1 = %d, equal=%v", code, reflect.DeepEqual(v1, env))
	}
	for _, tc := range []struct {
		token, path string
		want        int
		msg         string
	}{
		{e.tokenA, "/v1/workflows/rechnungsfreigabe/diagram?format=svg", 400, `"flowjson", "mermaid" or "blueprint"`},
		{e.tokenA, "/v1/workflows/klassifizieren/diagram?format=blueprint", 400, "klassifizieren is an agent, not a workflow"},
		{e.tokenA, "/v1/workflows/nobody/diagram?format=blueprint", 404, ""},
		{e.tokenA, "/v1/workflows/rechnungsfreigabe/diagram?format=blueprint&version=9", 404, ""},
		{e.tokenB, "/v1/workflows/rechnungsfreigabe/diagram?format=blueprint", 404, ""},
		{"", "/v1/workflows/rechnungsfreigabe/diagram?format=blueprint", 401, ""},
	} {
		var out map[string]string
		if code := e.call(tc.token, "GET", tc.path, nil, &out); code != tc.want || !strings.Contains(out["error"], tc.msg) {
			t.Errorf("%s = %d %v, want %d containing %q", tc.path, code, out, tc.want, tc.msg)
		}
	}
}

// Two workflows with the same code and agents whose packs only differ in a
// name that contains the old cache-key suffix and separators must not share a
// rendering, in either order of first request and in every format.
func TestDiagramCacheKeysAreUnambiguous(t *testing.T) {
	for _, order := range [][2]string{{"wa", "wb"}, {"wb", "wa"}} {
		mk := func(name string) agentloop.Capability {
			return agentloop.Capability{Name: name, Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) { return nil, nil }}
		}
		e := newEnvWith(t, func(o *workflow.Options) {
			for _, n := range []string{"x", "x|blueprint", "a", "b", "a,b"} {
				o.Capabilities[n] = mk(n)
			}
		}, false, 0)
		code := `const a = crm.lookup(input.id); return { a };`
		packs := map[string][]string{"wa": {"x"}, "wb": {"x|blueprint"}}
		packs2 := map[string][]string{"wa": {"a", "b"}, "wb": {"a,b"}}
		for _, ps := range []map[string][]string{packs, packs2} {
			for _, n := range []string{"wa", "wb"} {
				var out map[string]any
				if c := e.call(e.tokenA, "PUT", "/v1/definitions/"+n, map[string]any{"kind": "workflow", "code": code, "packs": ps[n]}, &out); c != http.StatusCreated {
					t.Fatalf("PUT %s = %d %v", n, c, out)
				}
			}
			for _, n := range order {
				var bp diagram.BlueprintEnvelope
				if c := e.call(e.tokenA, "GET", "/v1/workflows/"+n+"/diagram?format=blueprint", nil, &bp); c != 200 || bp.Meta.Workflow != n || len(bp.Blueprint.Nodes) == 0 {
					t.Errorf("%v %s blueprint = %d %+v", order, n, c, bp.Meta)
				}
				var env diagram.Envelope
				if c := e.call(e.tokenA, "GET", "/v1/workflows/"+n+"/diagram", nil, &env); c != 200 || env.Meta.Workflow != n || len(env.Diagram.Nodes) == 0 {
					t.Errorf("%v %s flowjson = %d", order, n, c)
				}
			}
		}
	}
}
