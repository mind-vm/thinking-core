package diagram

import (
	"strings"
	"testing"
)

const twoStages = `
stage("A");
agent("klassifizieren", {});
stage("B");
const r = createInvoice(1);
notify(r);
`

func TestIDsIgnoreCommentsAndWhitespace(t *testing.T) {
	noisy := "// vorweg\n\n\n" + strings.ReplaceAll(twoStages, "\n", "\n   /* x */\n\n\t")
	a, b := gen(t, twoStages), gen(t, noisy)
	if strings.Join(nodeIDs(a), "|") != strings.Join(nodeIDs(b), "|") || strings.Join(edgeIDs(a), "|") != strings.Join(edgeIDs(b), "|") {
		t.Fatalf("IDs moved:\n%v\n%v", nodeIDs(a), nodeIDs(b))
	}
}

func TestInsertingInOneStageKeepsTheIDsOfTheOther(t *testing.T) {
	changed := strings.Replace(twoStages, `agent("klassifizieren", {});`,
		`agent("klassifizieren", {});
sleep(1);
const x = f(1);
if (when("neu", input.a)) { agent("anschreiben", {}); }`, 1)
	a, b := gen(t, twoStages), gen(t, changed)
	inB := func(g *Graph) []string {
		var ids []string
		for _, id := range nodeIDs(g) {
			if strings.HasPrefix(id, "B/") {
				ids = append(ids, id)
			}
		}
		return ids
	}
	if strings.Join(inB(a), "|") != strings.Join(inB(b), "|") || len(inB(a)) == 0 {
		t.Fatalf("stage B IDs moved: %v vs %v", inB(a), inB(b))
	}
}

func TestRepeatedNamesGetNumbered(t *testing.T) {
	g := gen(t, `stage("s"); notify(1); notify(2); sleep(1); sleep(2);`)
	wantNodes(t, g, "s/stage:s", "s/effect:notify", "s/effect:notify#2", "s/wait:1", "s/wait:2", "s/end:1")
}

func TestIDsEscapeOnlySeparators(t *testing.T) {
	g := gen(t, `stage("a/b:c%d ü"); notify(1);`)
	wantNodes(t, g, "a%2Fb%3Ac%25d ü/stage:a%2Fb%3Ac%25d ü", "a%2Fb%3Ac%25d ü/effect:notify", "a%2Fb%3Ac%25d ü/end:1")
}

func TestEveryStageHasItsOwnOrdinals(t *testing.T) {
	g := gen(t, `stage("a"); sleep(1); stage("b"); sleep(1);`)
	wantNodes(t, g, "a/stage:a", "a/wait:1", "b/stage:b", "b/wait:1", "b/end:1")
}
