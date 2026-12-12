package ext_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/dop251/goja"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

// functionPaths lists every JS path under globalThis that holds a function,
// descending one level into plain objects (stores.list, _mcp_gh.createIssue).
func functionPaths(rt *goja.Runtime, skip map[string]bool) map[string]bool {
	out := map[string]bool{}
	global := rt.GlobalObject()
	for _, key := range global.Keys() {
		if skip[key] {
			continue
		}
		v := global.Get(key)
		if _, ok := goja.AssertFunction(v); ok {
			out[key] = true
			continue
		}
		if obj, ok := v.(*goja.Object); ok && obj.ClassName() == "Object" {
			for _, k := range obj.Keys() {
				if _, ok := goja.AssertFunction(obj.Get(k)); ok {
					out[key+"."+k] = true
				}
			}
		}
	}
	return out
}

// everyPack builds every pack of the module with fakes, so the coverage tests
// below hold the same list: a pack added to one is held to the other.
func everyPack(t *testing.T) []sandbox.Pack {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })

	mcpPack, err := ext.MCPPack(context.Background(), "gh", fakeToolSession{}, ext.MCPConfig{})
	if err != nil {
		t.Fatal(err)
	}
	packs := []sandbox.Pack{
		sandbox.RequirePack(),
		sandbox.FetchPack(context.Background()),
		sandbox.HttpModulePack(),
		sandbox.MarkdownModulePack(),
		sandbox.InputPack(nil),
		sandbox.AIPack(context.Background(), nil, ""),
		sandbox.SkillPack("custom", "return 1", "a skill"),
		ext.WorkspacePack(context.Background(), root, ext.WorkspaceOptions{}),
		ext.ExecPack(context.Background(), root, ext.ExecOptions{}),
		ext.EmailPack(nil),
		ext.SecretPack(nil),
		ext.SearchPack(nil),
		ext.StoresPack(nil),
		ext.BlocksPack(ext.BlocksOptions{}),
		mcpPack,
	}
	packs = append(packs, sandbox.SkillDiscoveryPack(nil), sandbox.HelpPack())
	return packs
}

// The gate is only a guarantee while it is the only way to bind a Go
// function. A pack that installs one by hand in Install (rt.Set of a raw
// closure) reaches the host without a policy, a grant or an event — so this
// builds every pack of the module with fakes and requires that each function
// the sandbox ends up holding, beyond the core's own, was registered through
// Func.
func TestEveryPackFunctionIsGated(t *testing.T) {
	packs := everyPack(t)

	core := map[string]bool{}
	for k := range functionPaths(sandbox.New().Runtime(), nil) {
		core[strings.SplitN(k, ".", 2)[0]] = true
	}
	// Defined by a pack in JS, not bound to Go: the skill's own body, run by
	// the gated wrapper of the same name.
	jsOnly := map[string]bool{"_skill_custom": true}

	sb := sandbox.New(packs...)
	gated := map[string]bool{}
	for _, spec := range sb.Specs() {
		g := spec.Global
		if g == "" {
			g = spec.Name
		}
		gated[g] = true
		for _, a := range spec.Aliases {
			gated[a] = true
		}
	}

	for path := range functionPaths(sb.Runtime(), core) {
		if !gated[path] && !jsOnly[path] {
			t.Errorf("%s is a function in the sandbox that was not bound through Sandbox.Func", path)
		}
	}
	// And the other way: a spec whose global is not there is a typo that
	// would leave the model calling a function that does not exist.
	for path := range gated {
		if !functionPaths(sb.Runtime(), core)[path] {
			t.Errorf("%s is registered but not reachable as a global", path)
		}
	}
}

type fakeToolSession struct{}

func (fakeToolSession) ListTools(context.Context) ([]ext.MCPTool, error) {
	return []ext.MCPTool{{Name: "create_issue"}, {Name: "ping", ReadOnly: true}}, nil
}

func (fakeToolSession) CallTool(context.Context, string, map[string]any) (ext.MCPResult, error) {
	return ext.MCPResult{}, nil
}

// Untrusted tells a host which results carry text a third party wrote. A Read
// that returns foreign text (search, an MCP tool) is invisible to the class
// alone, so this pins it by name; and every External function of the ext
// packs reaches off the host, so what comes back is foreign too.
func TestForeignTextFunctionsAreUntrusted(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	mcpPack, err := ext.MCPPack(context.Background(), "gh", fakeToolSession{}, ext.MCPConfig{})
	if err != nil {
		t.Fatal(err)
	}
	sb := sandbox.New(
		ext.WorkspacePack(context.Background(), root, ext.WorkspaceOptions{}),
		ext.ExecPack(context.Background(), root, ext.ExecOptions{}),
		ext.EmailPack(nil),
		ext.SearchPack(nil),
		ext.StoresPack(nil),
		mcpPack,
	)
	seen := map[string]bool{}
	for _, sp := range sb.Specs() {
		want := sp.Class == sandbox.External || sp.Name == "documentSearch" || strings.HasPrefix(sp.Name, "mcp.gh.")
		seen[sp.Name] = true
		if sp.Untrusted != want {
			t.Errorf("%s: Untrusted = %v, want %v", sp.Name, sp.Untrusted, want)
		}
	}
	for _, n := range []string{"documentSearch", "mcp.gh.create_issue", "mcp.gh.ping"} {
		if !seen[n] {
			t.Errorf("%s was not registered, so the check above proved nothing about it", n)
		}
	}
}

// Every function a pack binds states how a simulation answers it: Simulate, or
// NoSimulation with a reason. A pack that states neither is a gap in every
// simulation, silently, so the list is the same one the gating test holds.
func TestEveryPackFunctionCanBeSimulated(t *testing.T) {
	sb := sandbox.New(everyPack(t)...)
	// The sandbox package's own packs state their positions in a separate
	// change (C2a); until it lands they would fail here for a reason that is
	// not this package's. Delete this set then, so the list is the whole list.
	sandboxOwned := map[string]bool{"fetch": true, "http": true, "skillList": true, "skillGet": true, "help": true}
	var specs []sandbox.FuncSpec
	for _, sp := range sb.Specs() {
		if !sandboxOwned[sp.Name] {
			specs = append(specs, sp)
		}
	}
	if gaps := sandbox.SimulationGaps(specs); gaps != nil {
		t.Errorf("functions with no stated simulation position: %v", gaps)
	}
	// The packs that own their semantics must answer; the rest must say why not.
	want := map[string]bool{ // true: Simulate
		"readFile": true, "writeFile": true, "editFile": true, "listDir": true, "glob": true, "grep": true,
		"sendEmail": true, "secret": true,
		"exec": false, "documentSearch": false, "stores.list": false, "stores.read": false,
		"mcp.gh.create_issue": false, "mcp.gh.ping": false,
	}
	seen := map[string]bool{}
	for _, sp := range sb.Specs() {
		if w, ok := want[sp.Name]; ok {
			seen[sp.Name] = true
			if (sp.Simulate != nil) != w {
				t.Errorf("%s: Simulate present = %v, want %v", sp.Name, sp.Simulate != nil, w)
			}
			if !w && len(sp.NoSimulation) < 20 {
				t.Errorf("%s: NoSimulation needs a reason, got %q", sp.Name, sp.NoSimulation)
			}
		}
	}
	for n := range want {
		if !seen[n] {
			t.Errorf("%s was not registered, so the check above proved nothing about it", n)
		}
	}
}
