package diagram

import (
	"strings"
	"testing"
)

// signalScripts are signal() in the places a script can put it, for the fuzz
// seeds and the property tests below.
var signalScripts = []string{
	`stage("a"); signal("zahlungseingang");`,
	`stage("a"); const z = signal("zahlungseingang", {timeout: ms("30d")}); when("bezahlt", !z.timedOut);`,
	`stage("a"); signal("x"); sleep(1); signal("x", {timeout: 5000});`,
	`stage("a"); signal("1"); sleep(1); signal("1");`,
	`stage("a"); try { signal("x"); } catch (e) { notify(1); }`,
	`signal("x"); stage("b"); signal("y");`,
}

func TestSignalIsAWaitNamedAfterTheSignal(t *testing.T) {
	g := gen(t, `stage("zahlung"); const z = signal("zahlungseingang", {timeout: ms("30d")});`)
	wantNodes(t, g, "zahlung/stage:zahlung", "zahlung/wait:signal zahlungseingang", "zahlung/end:1")
	n := node(t, g, "zahlung/wait:signal zahlungseingang")
	if n.Type != kindWait {
		t.Fatalf("type = %s", n.Type)
	}
	if n.Data["label"] != "wartet auf Signal „zahlungseingang“" {
		t.Errorf("label = %v", n.Data["label"])
	}
	if n.Data["signal"] != "zahlungseingang" || n.Data["timeout"] != `ms("30d")` {
		t.Errorf("data = %v", n.Data)
	}
	if !strings.Contains(g.Mermaid(), "wartet auf Signal „zahlungseingang“") {
		t.Errorf("mermaid lacks the label:\n%s", g.Mermaid())
	}
}

func TestSignalWithoutTimeoutHasNoTimeoutData(t *testing.T) {
	g := gen(t, `stage("s"); signal("x");`)
	if _, ok := node(t, g, "s/wait:signal x").Data["timeout"]; ok {
		t.Error("a signal without a timeout shows one")
	}
}

// A signal may be called "1", as a sleep's ordinal is: their IDs must still
// differ, and each keeps its number when the other is added.
func TestSignalIDsDoNotCollideWithSleepOrdinals(t *testing.T) {
	g := gen(t, `stage("s"); sleep(1); signal("1"); signal("1"); sleep(2);`)
	wantNodes(t, g, "s/stage:s", "s/wait:1", "s/wait:signal 1", "s/wait:signal 1#2", "s/wait:2", "s/end:1")
}

func TestSignalIsLocatedByItsCall(t *testing.T) {
	code := "stage(\"s\");\nconst z = signal(\"x\", {timeout: ms(\"1h\")});"
	g := gen(t, code)
	for _, needle := range []string{`signal("x"`, `ms("1h")`} {
		if got, ok := g.Locate([]Pos{posOf(t, code, needle)}); !ok || got != "s/wait:signal x" {
			t.Errorf("%s: Locate = %q, %v", needle, got, ok)
		}
	}
}

func TestSignalScriptsAreWellFormed(t *testing.T) {
	for _, code := range signalScripts {
		g := gen(t, code)
		if validate(t, diagramJSON(t, g)) != nil {
			t.Errorf("not valid FlowJSON: %s", code)
		}
		_ = g.Mermaid()
	}
}
