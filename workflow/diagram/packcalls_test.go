package diagram

import (
	"slices"
	"strings"
	"testing"
)

// A pack call is found in the script, not in a list the host hands over: the
// names the host binds are not known without building its capabilities.
func TestPackCallsAreFreeIdentifierRoots(t *testing.T) {
	g := gen(t, `
const c = crm.lookup(input.id);
const w = hostFn(c);
const n = vault.secrets.read("k");
return { c, w, n };`)
	wantNodes(t, g, "/code:crm.lookup", "/code:hostFn", "/code:vault.secrets.read", "/end:1")
}

func TestNotPackCalls(t *testing.T) {
	// Standard globals, the sandbox's own, locals of every kind and call
	// results are not host functions.
	g := gen(t, `
const { items, total: sum } = input;
const [first] = items;
function helper(x) { return x + 1; }
const arrow = (p) => p;
let s = JSON.stringify(input) + Math.max(1, 2) + String(1) + parseInt("1");
log(s); console.log(s); text(s);
items.map(arrow);
first.name.trim();
helper(sum);
try { arrow(1); } catch (err) { err.message.trim(); }
return 1;`)
	if ids := nodeIDs(g); slices.ContainsFunc(ids, func(id string) bool {
		_, name, ok := strings.Cut(id, "/code:")
		return ok && (name == "" || name[0] < '0' || name[0] > '9')
	}) {
		t.Fatalf("a non-pack call was drawn as a pack call: %v", ids)
	}
}

func TestShadowedEffectIsNotAnEffect(t *testing.T) {
	g := gen(t, `function notify(x) { return x; } notify(1); return 1;`)
	if slices.Contains(nodeIDs(g), "/effect:notify") {
		t.Fatalf("a local function named like an effect was drawn as an effect: %v", nodeIDs(g))
	}
}
