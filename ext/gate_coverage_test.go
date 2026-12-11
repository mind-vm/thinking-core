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

// The gate is only a guarantee while it is the only way to bind a Go
// function. A pack that installs one by hand in Install (rt.Set of a raw
// closure) reaches the host without a policy, a grant or an event — so this
// builds every pack of the module with fakes and requires that each function
// the sandbox ends up holding, beyond the core's own, was registered through
// Func.
func TestEveryPackFunctionIsGated(t *testing.T) {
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
