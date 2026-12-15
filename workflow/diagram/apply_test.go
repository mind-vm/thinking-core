package diagram

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

var limits = EditLimits{Roles: []string{"finance", "controlling"}, MaxTTL: 365 * 24 * time.Hour, MaxWait: 365 * 24 * time.Hour}

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func apply(t *testing.T, code string, lim EditLimits, es ...Edit) Applied {
	t.Helper()
	a, err := Apply(code, opts, es, lim)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return a
}

// replaceOnce is the expected result of an edit that changes exactly one run
// of bytes: the original with that run swapped.
func replaceOnce(t *testing.T, code, old, new string) string {
	t.Helper()
	if strings.Count(code, old) != 1 {
		t.Fatalf("%q occurs %d times in the original", old, strings.Count(code, old))
	}
	return strings.Replace(code, old, new, 1)
}

func wantCode(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("code differs:\n--- got\n%s\n--- want\n%s", got, want)
	}
}

func TestThresholdChangesOnlyTheNumber(t *testing.T) {
	code := lead(t)
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "prüfung/branch:über Limit", Value: raw("15000")})
	wantCode(t, a.Code, replaceOnce(t, code, "const LIMIT = 10000;", "const LIMIT = 15000;"))
	if !reflect.DeepEqual(a.Steps, []Step{{Op: "set_threshold", Node: "prüfung/branch:über Limit", Label: "Schwelle", Was: "10 000", Now: "15 000"}}) {
		t.Errorf("steps: %+v", a.Steps)
	}
	if !reflect.DeepEqual(a.Warnings, []string{"lines 1, 16 still name 10 000; the diagram does not change comments or text"}) {
		t.Errorf("warnings: %q", a.Warnings)
	}
	if len(a.Renamed) != 0 {
		t.Errorf("renamed: %v", a.Renamed)
	}
}

func TestThresholdShortestDecimal(t *testing.T) {
	code := kAgent + "if (when(\"a\", k.x > 7.5)) return 1;\n"
	for _, c := range []struct{ in, out string }{
		{"12.25", "12.25"}, {"12.250", "12.25"}, {"0", "0"}, {"1e3", "1000"}, {"1000000000000000", "1000000000000000"}, {"0.1", "0.1"},
	} {
		a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:a", Value: raw(c.in)})
		wantCode(t, a.Code, replaceOnce(t, code, "k.x > 7.5", "k.x > "+c.out))
	}
}

func TestThresholdThroughALiteralInTheComparison(t *testing.T) {
	code := kAgent + "if (when(\"a\", 100 >= k.x)) return 1;\n"
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:a", Value: raw("250")})
	wantCode(t, a.Code, replaceOnce(t, code, "100 >= k.x", "250 >= k.x"))
}

// The label carries the old number, spelled as the author wrote it.
func TestThresholdRewritesTheLabelInItsOwnSpelling(t *testing.T) {
	const (
		nbsp = "\u00a0"
		nnbs = "\u202f"
	)
	cases := []struct{ old, new string }{
		{"10000", "15000"},
		{"10.000", "15.000"},
		{"10 000", "15 000"},
		{"10,000", "15,000"},
		{"10" + nnbs + "000", "15" + nnbs + "000"},
		{"10" + nbsp + "000", "15" + nbsp + "000"},
		{"10'000", "15'000"},
	}
	for _, c := range cases {
		code := "const LIMIT = 10000;\n" + kAgent + "if (when(\"Betrag über " + c.old + " €\", k.betrag > LIMIT)) return 1;\n"
		a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:Betrag über " + c.old + " €", Value: raw("15000")})
		want := replaceOnce(t, replaceOnce(t, code, "LIMIT = 10000", "LIMIT = 15000"), "Betrag über "+c.old, "Betrag über "+c.new)
		wantCode(t, a.Code, want)
		if got, want := a.Renamed["/branch:Betrag über "+c.old+" €"], "/branch:Betrag über "+c.new+" €"; got != want {
			t.Errorf("%q: renamed to %q, want %q", c.old, got, want)
		}
	}
}

func TestThresholdLabelWithDecimals(t *testing.T) {
	code := kAgent + "if (when(\"ab 7,5 Stück\", k.x > 7.5)) return 1;\n"
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:ab 7,5 Stück", Value: raw("12.25")})
	wantCode(t, a.Code, "const k = agent(\"klassifizieren\", {});\nif (when(\"ab 12,25 Stück\", k.x > 12.25)) return 1;\n")
	if a.Renamed["/branch:ab 7,5 Stück"] != "/branch:ab 12,25 Stück" {
		t.Errorf("renamed: %v", a.Renamed)
	}
}

func TestThresholdLabelWithoutANumberIsKept(t *testing.T) {
	code := kAgent + "if (when(\"zu teuer\", k.x > 100)) return 1;\n"
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:zu teuer", Value: raw("200")})
	wantCode(t, a.Code, replaceOnce(t, code, "> 100", "> 200"))
	if len(a.Renamed) != 0 {
		t.Errorf("renamed: %v", a.Renamed)
	}
}

func TestThresholdAmbiguousLabel(t *testing.T) {
	code := "const LIMIT = 10000;\n" + kAgent + "if (when(\"zwischen 5 000 und 10 000\", k.x > LIMIT)) return 1;\n"
	id := "/branch:zwischen 5 000 und 10 000"
	_, err := Apply(code, opts, []Edit{{Op: OpSetThreshold, Node: id, Value: raw("15000")}}, limits)
	wantRefusal(t, err, 0, id, CodeAmbiguousLabel,
		"the branch label \"zwischen 5 000 und 10 000\" holds a number and it is not certain which one is the threshold. Pass \"label\" with the label the branch should have after the change.")
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: id, Value: raw("15000"), Label: "zwischen 5 000 und 15 000"})
	wantCode(t, a.Code, "const LIMIT = 15000;\n"+kAgent+"if (when(\"zwischen 5 000 und 15 000\", k.x > LIMIT)) return 1;\n")
	if a.Renamed[id] != "/branch:zwischen 5 000 und 15 000" {
		t.Errorf("renamed: %v", a.Renamed)
	}
}

// The same number twice is as unclear as two numbers.
func TestThresholdOldValueTwiceInTheLabelIsAmbiguous(t *testing.T) {
	code := kAgent + "if (when(\"10 000 oder 10000\", k.x > 10000)) return 1;\n"
	_, err := Apply(code, opts, []Edit{{Op: OpSetThreshold, Node: "/branch:10 000 oder 10000", Value: raw("1")}}, limits)
	var ee *EditError
	if !errors.As(err, &ee) || ee.Code != CodeAmbiguousLabel {
		t.Fatalf("got %v", err)
	}
}

func TestThresholdExplicitLabelWins(t *testing.T) {
	code := kAgent + "if (when('Betrag über 10 000', k.x > 10000)) return 1;\n"
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:Betrag über 10 000", Value: raw("20000"), Label: "it's \"big\""})
	wantCode(t, a.Code, "const k = agent(\"klassifizieren\", {});\nif (when('it\\'s \"big\"', k.x > 20000)) return 1;\n")
}

func TestThresholdThroughALabelThatIsNotPlain(t *testing.T) {
	// An escape in the label: its source is not its value, so it is not
	// rewritten in place.
	code := kAgent + "if (when(\"ab 10\\u00a0000\", k.x > 10000)) return 1;\n"
	_, err := Apply(code, opts, []Edit{{Op: OpSetThreshold, Node: "/branch:ab 10\u00a0000", Value: raw("20000")}}, limits)
	var ee *EditError
	if !errors.As(err, &ee) || ee.Code != CodeAmbiguousLabel {
		t.Fatalf("got %v", err)
	}
}

func TestDeadlineMahnfristChangesOnlyTheDuration(t *testing.T) {
	code := lead(t)
	id := "zahlung/wait:signal zahlungseingang"
	a := apply(t, code, limits, Edit{Op: OpSetDeadline, Node: id, Value: raw(`"45d"`)})
	wantCode(t, a.Code, replaceOnce(t, code, `ms("30d")`, `ms("45d")`))
	if !reflect.DeepEqual(a.Steps, []Step{{Op: "set_deadline", Node: id, Label: "Mahnfrist (Standard)", Was: "30d", Now: "45d"}}) {
		t.Errorf("steps: %+v", a.Steps)
	}
	if len(a.Warnings) != 0 || len(a.Renamed) != 0 {
		t.Errorf("warnings %q renamed %v", a.Warnings, a.Renamed)
	}
}

func TestDeadlineOtherFields(t *testing.T) {
	code := lead(t)
	a := apply(t, code, limits,
		Edit{Op: OpSetDeadline, Node: "prüfung/approval:finance", Value: raw(`"36h"`)},
		Edit{Op: OpSetDeadline, Node: "rechnung/fork:1", Value: raw(`"15m"`)})
	want := replaceOnce(t, replaceOnce(t, code, `{ ttl: ms("2d") }`, `{ ttl: ms("36h") }`), `{ timeout: ms("10m") }`, `{ timeout: ms("15m") }`)
	wantCode(t, a.Code, want)
	if !reflect.DeepEqual(a.Steps, []Step{
		{Op: "set_deadline", Node: "prüfung/approval:finance", Label: "Frist der Freigabe durch finance", Was: "2d", Now: "36h"},
		{Op: "set_deadline", Node: "rechnung/fork:1", Label: "Frist der parallelen Schritte", Was: "10m", Now: "15m"},
	}) {
		t.Errorf("steps: %+v", a.Steps)
	}
	s := "stage(\"a\"); sleep(ms(\"5m\"));\nsignal(\"x\", { timeout: ms(\"1h\") });\n"
	a = apply(t, s, limits,
		Edit{Op: OpSetDeadline, Node: "a/wait:1", Value: raw(`"6m"`)},
		Edit{Op: OpSetDeadline, Node: "a/wait:signal x", Value: raw(`"2h"`)})
	wantCode(t, a.Code, "stage(\"a\"); sleep(ms(\"6m\"));\nsignal(\"x\", { timeout: ms(\"2h\") });\n")
	if a.Steps[0].Label != "Wartezeit" || a.Steps[1].Label != "Frist für das Signal „x“" {
		t.Errorf("steps: %+v", a.Steps)
	}
}

func wantRefusal(t *testing.T, err error, index int, node, code, msg string) {
	t.Helper()
	var ee *EditError
	if !errors.As(err, &ee) {
		t.Fatalf("want a refusal %s, got %v", code, err)
	}
	if ee.Index != index || ee.Node != node || ee.Code != code || ee.Message != msg {
		t.Fatalf("refusal:\n got  %d %q %s %q\n want %d %q %s %q", ee.Index, ee.Node, ee.Code, ee.Message, index, node, code, msg)
	}
}

func TestAddApprovalAfterFinanceWithItsData(t *testing.T) {
	code := lead(t)
	a := apply(t, code, limits, Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "after", Role: "controlling", TTL: "2d", DataFrom: "prüfung/approval:finance"})
	lines := strings.Split(code, "\n")
	want := strings.Join(append(append(append([]string{}, lines[:21]...),
		`  const freigabe_controlling = approve("controlling", { kunde: k.kunde, betrag: k.betrag }, { ttl: ms("2d") });`,
		`  if (when("nicht freigegeben durch controlling", !freigabe_controlling)) return { status: "abgelehnt" };`),
		lines[21:]...), "\n")
	wantCode(t, a.Code, want)
	if len(a.Renamed) != 0 || len(a.Warnings) != 0 {
		t.Errorf("renamed %v warnings %q", a.Renamed, a.Warnings)
	}
	if !reflect.DeepEqual(a.Steps, []Step{{Op: "add_approval", Node: "prüfung/approval:finance", Label: "Freigabe durch controlling nach finance"}}) {
		t.Errorf("steps: %+v", a.Steps)
	}
	before, after := gen(t, code), gen(t, a.Code)
	if len(after.Nodes) != len(before.Nodes)+2 {
		t.Fatalf("nodes %d -> %d", len(before.Nodes), len(after.Nodes))
	}
	node(t, after, "prüfung/approval:controlling")
	node(t, after, "prüfung/end:2")
	wantEdges(t, after, "prüfung/approval:finance#approved->prüfung/approval:controlling")
	wantEdits(t, after, "prüfung/approval:controlling", `{`+bothPositions+`,"set_deadline":{"field":"ttl","value":"2d"}}`)
}

func TestAddApprovalBeforeASameRoleApprovalRenamesTheOldOne(t *testing.T) {
	code := lead(t)
	a := apply(t, code, limits, Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "before", Role: "finance", TTL: "1d", DataFrom: "prüfung/approval:finance"})
	lines := strings.Split(code, "\n")
	want := strings.Join(append(append(append([]string{}, lines[:17]...),
		`  const freigabe_finance = approve("finance", { kunde: k.kunde, betrag: k.betrag }, { ttl: ms("1d") });`,
		`  if (when("nicht freigegeben durch finance", !freigabe_finance)) return { status: "abgelehnt" };`),
		lines[17:]...), "\n")
	wantCode(t, a.Code, want)
	if !reflect.DeepEqual(a.Renamed, map[string]string{
		"prüfung/approval:finance": "prüfung/approval:finance#2",
		"prüfung/end:1":            "prüfung/end:2",
	}) {
		t.Errorf("renamed: %v", a.Renamed)
	}
}

// The inserted variable avoids every name the script uses anywhere.
func TestAddApprovalVariableNames(t *testing.T) {
	code := "stage(\"a\");\nconst freigabe_finance = 1;\nnotify(freigabe_finance);\n"
	a := apply(t, code, EditLimits{Roles: []string{"finance", "Buchhaltung Leitung"}}, Edit{Op: OpAddApproval, Node: "a/effect:notify", Position: "before", Role: "finance", TTL: "1d", OnReject: raw("null")})
	wantCode(t, a.Code, "stage(\"a\");\nconst freigabe_finance = 1;\n"+
		"const freigabe_finance_2 = approve(\"finance\", null, { ttl: ms(\"1d\") });\n"+
		"if (when(\"nicht freigegeben durch finance\", !freigabe_finance_2)) return null;\n"+
		"notify(freigabe_finance);\n")
	if !reflect.DeepEqual(a.Warnings, []string{"the new approval passes no data, so the approver sees none; pass data_from to show the data of an existing approval"}) {
		t.Errorf("warnings: %q", a.Warnings)
	}
	b := apply(t, code, EditLimits{Roles: []string{"Buchhaltung Leitung"}}, Edit{Op: OpAddApproval, Node: "a/effect:notify", Position: "after", Role: "Buchhaltung Leitung", TTL: "1d", OnReject: raw("1")})
	wantCode(t, b.Code, "stage(\"a\");\nconst freigabe_finance = 1;\nnotify(freigabe_finance);\n"+
		"const freigabe_Buchhaltung_Leitung = approve(\"Buchhaltung Leitung\", null, { ttl: ms(\"1d\") });\n"+
		"if (when(\"nicht freigegeben durch Buchhaltung Leitung\", !freigabe_Buchhaltung_Leitung)) return 1;\n")
}

func TestAddApprovalCopiesTheRejectionOfItsDataSource(t *testing.T) {
	// on_reject given: used, compacted, with U+2028 and U+2029 written out.
	code := lead(t)
	a := apply(t, code, limits, Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "after", Role: "controlling", TTL: "2d",
		OnReject: raw("{ \"grund\": \"a\u2028b\", \"n\": [1, 2] }")})
	if !strings.Contains(a.Code, `return {"grund":"a\u2028b","n":[1,2]};`) || strings.ContainsRune(a.Code, '\u2028') {
		t.Errorf("on_reject not written as expected:\n%s", a.Code)
	}
	// A raw U+2028 in the JSON text itself.
	a = apply(t, code, limits, Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "after", Role: "controlling", TTL: "2d",
		OnReject: json.RawMessage("\"x\u2028y\u2029z\"")})
	if !strings.Contains(a.Code, `return "x\u2028y\u2029z";`) || strings.ContainsRune(a.Code, '\u2028') || strings.ContainsRune(a.Code, '\u2029') {
		t.Errorf("raw separators survived:\n%s", a.Code)
	}
}

func TestLineEndingsAndIndentation(t *testing.T) {
	for _, c := range []struct{ name, eol, indent string }{{"crlf", "\r\n", "  "}, {"tabs", "\n", "\t"}, {"cr", "\r", "  "}, {"tabs crlf", "\r\n", "\t"}} {
		t.Run(c.name, func(t *testing.T) {
			code := strings.ReplaceAll(strings.ReplaceAll(lead(t), "\n  ", "\n\x00"), "\x00", c.indent)
			code = strings.ReplaceAll(code, "\n", c.eol)
			// Thresholds and deadlines change the same bytes whatever the file looks like.
			a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "prüfung/branch:über Limit", Value: raw("15000")})
			wantCode(t, a.Code, replaceOnce(t, code, "LIMIT = 10000", "LIMIT = 15000"))
			a = apply(t, code, limits, Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "after", Role: "controlling", TTL: "2d", DataFrom: "prüfung/approval:finance"})
			ins := c.indent + `const freigabe_controlling = approve("controlling", { kunde: k.kunde, betrag: k.betrag }, { ttl: ms("2d") });` + c.eol +
				c.indent + `if (when("nicht freigegeben durch controlling", !freigabe_controlling)) return { status: "abgelehnt" };`
			after := c.indent + `if (when("nicht freigegeben", !ok)) return { status: "abgelehnt" };`
			wantCode(t, a.Code, replaceOnce(t, code, after, after+c.eol+ins))
			a = apply(t, code, limits, Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "before", Role: "controlling", TTL: "2d", DataFrom: "prüfung/approval:finance"})
			before := c.indent + `const ok = approve(`
			wantCode(t, a.Code, replaceOnce(t, code, before, ins+c.eol+before))
		})
	}
}

func TestAddApprovalOnALineShared(t *testing.T) {
	code := "stage(\"a\"); const k = agent(\"klassifizieren\", {}); notify(k)"
	a := apply(t, code, limits, Edit{Op: OpAddApproval, Node: "a/effect:notify", Position: "before", Role: "finance", TTL: "1d", OnReject: raw("0")})
	wantCode(t, a.Code, "stage(\"a\"); const k = agent(\"klassifizieren\", {}); "+
		`const freigabe_finance = approve("finance", null, { ttl: ms("1d") }); if (when("nicht freigegeben durch finance", !freigabe_finance)) return 0; notify(k)`)
	code = "stage(\"a\"); notify(1) // fertig\n"
	a = apply(t, code, limits, Edit{Op: OpAddApproval, Node: "a/effect:notify", Position: "after", Role: "finance", TTL: "1d", OnReject: raw("0")})
	wantCode(t, a.Code, "stage(\"a\"); notify(1); "+
		`const freigabe_finance = approve("finance", null, { ttl: ms("1d") }); if (when("nicht freigegeben durch finance", !freigabe_finance)) return 0; // fertig`+"\n")
}

func TestEditsApplyInOrderAgainstTheGraphBefore(t *testing.T) {
	code := lead(t)
	// The second edit names the node the first one added.
	a := apply(t, code, limits,
		Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "after", Role: "controlling", TTL: "2d", DataFrom: "prüfung/approval:finance"},
		Edit{Op: OpSetDeadline, Node: "prüfung/approval:controlling", Value: raw(`"3d"`)})
	if !strings.Contains(a.Code, `approve("controlling", { kunde: k.kunde, betrag: k.betrag }, { ttl: ms("3d") })`) {
		t.Errorf("second edit missed the first one's node:\n%s", a.Code)
	}
	if len(a.Steps) != 2 {
		t.Errorf("steps: %+v", a.Steps)
	}
	// A rename of the first edit is followed by the second, and reported once,
	// from the id the caller started with.
	code2 := "const LIMIT = 10000;\n" + kAgent + "if (when(\"über 10 000\", k.x > LIMIT)) return 1;\n"
	a = apply(t, code2, limits,
		Edit{Op: OpSetThreshold, Node: "/branch:über 10 000", Value: raw("20000")},
		Edit{Op: OpSetThreshold, Node: "/branch:über 20 000", Value: raw("30000")})
	wantCode(t, a.Code, "const LIMIT = 30000;\n"+kAgent+"if (when(\"über 30 000\", k.x > LIMIT)) return 1;\n")
	if !reflect.DeepEqual(a.Renamed, map[string]string{"/branch:über 10 000": "/branch:über 30 000"}) {
		t.Errorf("renamed: %v", a.Renamed)
	}
}

func TestAllOrNothing(t *testing.T) {
	code := lead(t)
	_, err := Apply(code, opts, []Edit{
		{Op: OpSetDeadline, Node: "zahlung/wait:signal zahlungseingang", Value: raw(`"45d"`)},
		{Op: OpSetThreshold, Node: "prüfung/branch:über Limit", Value: raw("10000")},
	}, limits)
	wantRefusal(t, err, 1, "prüfung/branch:über Limit", CodeUnchanged, "the threshold is already 10000; pass a different value")
}

func TestApplyIsDeterministic(t *testing.T) {
	code := lead(t)
	es := []Edit{
		{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "before", Role: "finance", TTL: "1d", DataFrom: "prüfung/approval:finance"},
		{Op: OpSetThreshold, Node: "prüfung/branch:über Limit", Value: raw("12345.5")},
	}
	first := apply(t, code, limits, es...)
	for i := 0; i < 20; i++ {
		again := apply(t, code, limits, es...)
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("run %d differs:\n%+v\n%+v", i, first, again)
		}
	}
}

// An edit on a node whose data.edits says blocked is refused with that code.
func TestBlockedOffersAreRefusedWithTheirCode(t *testing.T) {
	code := "const L = 10;\n" + kAgent + "if (when(\"a\", k.x > L)) return 1;\nif (when(\"b\", k.y > L)) return 2;\n"
	g := gen(t, code)
	if blockedOf(t, g, "/branch:a", "set_threshold") != BlockedSharedConstant {
		t.Fatal("the diagram does not say shared_constant")
	}
	_, err := Apply(code, opts, []Edit{{Op: OpSetThreshold, Node: "/branch:a", Value: raw("20")}}, limits)
	wantRefusal(t, err, 0, "/branch:a", "shared_constant",
		"Constant L is read on lines 3, 4, so changing it here would change all of them. Ask the assistant to change the workflow code instead.")
}

// Every node, every op: what data.edits marks blocked is refused with exactly
// that code, never applied and never an internal error.
func TestEveryBlockedOfferIsRefusedWithItsCode(t *testing.T) {
	n := 0
	for name, code := range corpus(t) {
		g, err := Generate(code, opts)
		if err != nil {
			continue
		}
		for _, nd := range g.Nodes {
			offers, _ := nd.Data["edits"].(map[string]any)
			for op, v := range offers {
				o, _ := v.(map[string]any)
				bl, _ := o["blocked"].(string)
				if bl == "" {
					continue
				}
				n++
				e := Edit{Op: op, Node: nd.ID, Value: raw("1"), Position: "before", Role: "finance", TTL: "1d", OnReject: raw("1")}
				if op == OpSetDeadline {
					e.Value = raw(`"1d"`)
				}
				_, err := Apply(code, opts, []Edit{e}, limits)
				var ee *EditError
				if !errors.As(err, &ee) || ee.Code != bl || ee.Message == "" || strings.HasPrefix(ee.Message, "Die ") {
					t.Errorf("%s %s %s: want refusal %s with an English message, got %v", name, nd.ID, op, bl, err)
				}
			}
		}
	}
	if n < 5 {
		t.Fatalf("only %d blocked offers in the corpus", n)
	}
}

// A refusal says what to do next. One row per code, with its literal message.
func TestRefusalTable(t *testing.T) {
	lim := EditLimits{Roles: []string{"finance", "controlling"}, MaxTTL: 10 * 24 * time.Hour, MaxWait: 100 * 24 * time.Hour}
	l := lead(t)
	thr := "prüfung/branch:über Limit"
	appr := "prüfung/approval:finance"
	wait := "zahlung/wait:signal zahlungseingang"
	two := "const L = 10;\n" + kAgent + "if (when(\"a\", k.x > L)) return 1;\nif (when(\"b\", k.y > L)) return 2;\n"
	cond := func(c string) string { return kAgent + "if (when(\"a\", " + c + ")) return 1;\n" }
	sig := func(opt string) string { return "stage(\"a\");\nconst z = signal(\"x\", " + opt + ");\n" }
	add := func(mod func(*Edit)) Edit {
		e := Edit{Op: OpAddApproval, Node: appr, Position: "after", Role: "controlling", TTL: "2d", DataFrom: appr}
		mod(&e)
		return e
	}
	eleven := make([]Edit, 11)
	for i := range eleven {
		eleven[i] = Edit{Op: OpSetThreshold, Node: thr, Value: raw("15000")}
	}
	rows := []struct {
		name  string
		code  string
		edits []Edit
		index int
		node  string
		code_ string
		msg   string
	}{
		{"no edits", l, nil, 0, "", "no_edits", "the call holds no edits; pass at least one"},
		{"too many", l, eleven, 10, "", "too_many_edits", "11 edits in one call; the most is 10. Split them into several calls."},
		{"unknown op", l, []Edit{{Op: "delete_node", Node: thr}}, 0, thr, "unknown_op", `unknown op "delete_node"; the ops are set_threshold, set_deadline and add_approval`},
		{"unknown node", l, []Edit{{Op: OpSetThreshold, Node: "x/branch:nope"}}, 0, "x/branch:nope", "unknown_node",
			`there is no node "x/branch:nope" in the diagram. Use an id from the diagram as it is now; a label rewrite renames the branch, so after one use the Renamed id.`},
		{"offers nothing", l, []Edit{{Op: OpSetThreshold, Node: "prüfung/stage:prüfung"}}, 0, "prüfung/stage:prüfung", "not_editable",
			`node "prüfung/stage:prüfung" offers no edit. Pick a node whose data.edits lists set_threshold.`},
		{"offers something else", l, []Edit{{Op: OpSetThreshold, Node: appr}}, 0, appr, "not_editable",
			`node "prüfung/approval:finance" does not offer set_threshold; it offers add_approval, set_deadline.`},
		{"shared constant", two, []Edit{{Op: OpSetThreshold, Node: "/branch:a", Value: raw("20")}}, 0, "/branch:a", "shared_constant",
			"Constant L is read on lines 3, 4, so changing it here would change all of them. Ask the assistant to change the workflow code instead."},
		{"reassignable", "let L = 10;\n" + kAgent + "if (when(\"a\", k.x > L)) return 1;\n", []Edit{{Op: OpSetThreshold, Node: "/branch:a", Value: raw("20")}}, 0, "/branch:a", "reassignable",
			"L is declared with let or var and can change while the workflow runs, so it is not a fixed threshold. Ask the assistant to change the workflow code instead."},
		{"literal form", cond("k.x > 0x10"), []Edit{{Op: OpSetThreshold, Node: "/branch:a", Value: raw("20")}}, 0, "/branch:a", "literal_form",
			"The number 0x10 is hexadecimal, an exponent, negative or a BigInt; only plain decimal numbers can be edited. Ask the assistant to change the workflow code instead."},
		{"not a comparison", cond("k.x > 5 && k.y"), []Edit{{Op: OpSetThreshold, Node: "/branch:a", Value: raw("20")}}, 0, "/branch:a", "not_a_comparison",
			"The condition is not a single comparison with >, >=, < or <= against one number (it uses &&, ||, ! or equality, or both sides are fixed numbers). Ask the assistant to change the workflow code instead."},
		{"huge literal", cond("k.x > 10000000000000000"), []Edit{{Op: OpSetThreshold, Node: "/branch:a", Value: raw("20")}}, 0, "/branch:a", "bad_value",
			"The number 10000000000000000 is too large to edit from the diagram. Ask the assistant to change the workflow code instead."},
		{"number deadline", sig("{ timeout: 5000 }"), []Edit{{Op: OpSetDeadline, Node: "a/wait:signal x", Value: raw(`"1d"`)}}, 0, "a/wait:signal x", "number_deadline",
			`The deadline is a raw number of milliseconds. Ask the assistant to write it as ms("...") first.`},
		{"no deadline", sig("{}"), []Edit{{Op: OpSetDeadline, Node: "a/wait:signal x", Value: raw(`"1d"`)}}, 0, "a/wait:signal x", "no_deadline",
			"This step has no deadline; adding one changes what happens when time runs out. Ask the assistant to add it."},
		{"options unreadable", "const ok = approve(\"finance\", {}, { ...input.o, ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) return 1;\n", []Edit{{Op: OpSetDeadline, Node: "/approval:finance", Value: raw(`"2d"`)}}, 0, "/approval:finance", "options_unreadable",
			"The options of this call hold spreads, computed or repeated keys, so it is not clear which deadline applies. Ask the assistant to change the workflow code instead."},
		{"template deadline", sig("{ timeout: ms(`1d`) }"), []Edit{{Op: OpSetDeadline, Node: "a/wait:signal x", Value: raw(`"2d"`)}}, 0, "a/wait:signal x", "literal_form",
			`The duration is written as a template or with escape characters; only a plain ms("2d") can be edited. Ask the assistant to change the workflow code instead.`},
		{"placement", l, []Edit{add(func(e *Edit) { e.Node = "rechnung/agent:anschreiben" })}, 0, "rechnung/agent:anschreiben", "placement",
			"An approval cannot be inserted next to this step: it sits inside a parallel branch (all/race). Pick a step in the main flow, or ask the assistant to change the workflow code."},
		{"threshold not a number", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw(`"viel"`)}}, 0, thr, "bad_value",
			`the value must be a JSON number, for example 15000, not "viel"`},
		{"threshold missing", l, []Edit{{Op: OpSetThreshold, Node: thr}}, 0, thr, "bad_value",
			"set_threshold needs a value: the new number, for example 15000"},
		{"threshold negative", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw("-5")}}, 0, thr, "bad_value",
			"the value -5 is not a number from 0 to 1e15; pass a plain non-negative number"},
		{"threshold too large", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw("1e16")}}, 0, thr, "bad_value",
			"the value 1e16 is not a number from 0 to 1e15; pass a plain non-negative number"},
		{"threshold unchanged", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw("10000.0")}}, 0, thr, "unchanged",
			"the threshold is already 10000; pass a different value"},
		{"deadline unchanged", l, []Edit{{Op: OpSetDeadline, Node: wait, Value: raw(`"30d"`)}}, 0, wait, "unchanged",
			`the deadline is already "30d"; pass a different duration`},
		{"deadline grammar", l, []Edit{{Op: OpSetDeadline, Node: wait, Value: raw(`"bald"`)}}, 0, wait, "bad_duration",
			`"bald" is not a duration; write a number and a unit, such as "45d", "12h", "15m", "10s" or "500ms"`},
		{"deadline not a string", l, []Edit{{Op: OpSetDeadline, Node: wait, Value: raw(`45`)}}, 0, wait, "bad_duration",
			`the value must be a duration written as a JSON string, for example "45d"`},
		{"deadline too short", l, []Edit{{Op: OpSetDeadline, Node: wait, Value: raw(`"0s"`)}}, 0, wait, "bad_duration",
			`"0s" is shorter than one millisecond or not a usable number; pass a duration of at least 1ms`},
		{"wait too long", l, []Edit{{Op: OpSetDeadline, Node: wait, Value: raw(`"101d"`)}}, 0, wait, "bad_duration",
			`"101d" is longer than the longest allowed (100d); pass a shorter duration`},
		{"ttl too long", l, []Edit{{Op: OpSetDeadline, Node: appr, Value: raw(`"11d"`)}}, 0, appr, "bad_duration",
			`"11d" is longer than the longest allowed (10d); pass a shorter duration`},
		{"label empty", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw("15000"), Label: "   "}}, 0, thr, "bad_label",
			"the label is empty; pass the words the branch should show"},
		{"label control", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw("15000"), Label: "a\nb"}}, 0, thr, "bad_label",
			"the label holds a control character such as a line break; write it on one line"},
		{"label long", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw("15000"), Label: strings.Repeat("x", 201)}}, 0, thr, "bad_label",
			"the label is longer than 200 bytes or not valid text; pass a shorter one"},
		{"position", l, []Edit{add(func(e *Edit) { e.Position = "next to" })}, 0, appr, "bad_position",
			`position "next to" is not one of "before" or "after"`},
		{"no role", l, []Edit{add(func(e *Edit) { e.Role = "" })}, 0, appr, "unknown_role",
			"add_approval needs a role; the roles are controlling, finance; pick one of them"},
		{"unknown role", l, []Edit{add(func(e *Edit) { e.Role = "ceo" })}, 0, appr, "unknown_role",
			`there is no role "ceo"; the roles are controlling, finance; pick one of them`},
		{"no ttl", l, []Edit{add(func(e *Edit) { e.TTL = "" })}, 0, appr, "bad_duration",
			`add_approval needs a ttl, how long the approval may wait, for example "2d"`},
		{"bad ttl", l, []Edit{add(func(e *Edit) { e.TTL = "11d" })}, 0, appr, "bad_duration",
			`"11d" is longer than the longest allowed (10d); pass a shorter duration`},
		{"data_from missing node", l, []Edit{add(func(e *Edit) { e.DataFrom = "nope" })}, 0, appr, "bad_data_from",
			`data_from "nope" is not an approval of the diagram that passes data; name one that does, or leave data_from out`},
		{"data_from not an approval", l, []Edit{add(func(e *Edit) { e.DataFrom = "/agent:klassifizieren" })}, 0, appr, "bad_data_from",
			`data_from "/agent:klassifizieren" is not an approval of the diagram that passes data; name one that does, or leave data_from out`},
		{"on_reject required", l, []Edit{add(func(e *Edit) { e.DataFrom = "" })}, 0, appr, "on_reject_required",
			`add_approval needs on_reject, the value the workflow returns when nobody approves, for example {"status":"abgelehnt"}. It is copied only from a data_from approval that returns a plain literal.`},
		{"on_reject invalid", l, []Edit{add(func(e *Edit) { e.OnReject = raw("{status: 1}") })}, 0, appr, "bad_on_reject",
			`on_reject is not valid JSON (invalid character 's' looking for beginning of object key string); pass the value to return, for example {"status":"abgelehnt"}`},
		{"on_reject proto", l, []Edit{add(func(e *Edit) { e.OnReject = raw(`{"__proto__":1}`) })}, 0, appr, "bad_on_reject",
			"on_reject holds the key __proto__, which a script reads differently from JSON; rename the key"},
		{"on_reject big", l, []Edit{add(func(e *Edit) { e.OnReject = raw(`"` + strings.Repeat("x", 4096) + `"`) })}, 0, appr, "bad_on_reject",
			"on_reject is longer than 4096 bytes; pass a smaller value"},
		{"second edit refused", l, []Edit{{Op: OpSetThreshold, Node: thr, Value: raw("15000")}, {Op: OpSetThreshold, Node: thr, Value: raw("15000")}}, 1, thr, "unchanged",
			"the threshold is already 15000; pass a different value"},
	}
	seen := map[string]bool{}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			seen[r.code_] = true
			_, err := Apply(r.code, opts, r.edits, lim)
			wantRefusal(t, err, r.index, r.node, r.code_, r.msg)
		})
	}
	for _, code := range []string{CodeNoEdits, CodeTooManyEdits, CodeUnknownOp, CodeUnknownNode, CodeNotEditable, CodeUnchanged, CodeBadValue, CodeBadDuration,
		CodeBadLabel, CodeAmbiguousLabel, CodeBadPosition, CodeUnknownRole, CodeBadDataFrom, CodeDataScope, CodeOnRejectRequired, CodeBadOnReject,
		BlockedSharedConstant, BlockedReassignable, BlockedLiteralForm, BlockedNotAComparison, BlockedNumberDeadline, BlockedNoDeadline,
		BlockedPlacement, BlockedBadValue, BlockedOptions} {
		if !seen[code] && code != CodeAmbiguousLabel && code != CodeDataScope {
			t.Errorf("no row for refusal code %s", code)
		}
	}
}

func TestDataScope(t *testing.T) {
	// The first approval's data names a constant declared after the place the
	// new one goes, and one declared inside a block.
	late := "stage(\"a\");\nnotify(1);\nconst ok = approve(\"finance\", { n: later, k: input.x }, { ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) return null;\nconst later = 1;\n"
	_, err := Apply(late, opts, []Edit{{Op: OpAddApproval, Node: "a/effect:notify", Position: "before", Role: "finance", TTL: "1d", DataFrom: "a/approval:finance"}}, limits)
	wantRefusal(t, err, 0, "a/effect:notify", CodeDataScope,
		`the data of "a/approval:finance" uses later, which does not mean the same at the place the new approval goes (it is declared later, in a nested place, or more than once). Leave data_from out, or pick an approval whose data only uses constants declared above.`)
	// A name bound twice (here also as a catch parameter) is not the same
	// thing in both places.
	twice := "const e = 1;\nstage(\"a\");\ntry { notify(1); } catch (e) { notify(2); }\nconst ok = approve(\"finance\", { n: e }, { ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) return null;\n"
	_, err = Apply(twice, opts, []Edit{{Op: OpAddApproval, Node: "a/approval:finance", Position: "before", Role: "finance", TTL: "1d", DataFrom: "a/approval:finance"}}, limits)
	wantRefusal(t, err, 0, "a/approval:finance", CodeDataScope,
		`the data of "a/approval:finance" uses e, which does not mean the same at the place the new approval goes (it is declared later, in a nested place, or more than once). Leave data_from out, or pick an approval whose data only uses constants declared above.`)
	// A global and an earlier const are fine, and the data is copied as written.
	ok := "const k = agent(\"klassifizieren\", {});\nstage(\"a\");\nconst ok = approve(\"finance\", { n: k.n, m: input.m,\n  z: Math.max(1, 2) }, { ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) return { status: \"nein\" };\n"
	a := apply(t, ok, limits, Edit{Op: OpAddApproval, Node: "a/approval:finance", Position: "after", Role: "controlling", TTL: "1d", DataFrom: "a/approval:finance"})
	wantCode(t, a.Code, ok+"const freigabe_controlling = approve(\"controlling\", { n: k.n, m: input.m,\n  z: Math.max(1, 2) }, { ttl: ms(\"1d\") });\n"+
		"if (when(\"nicht freigegeben durch controlling\", !freigabe_controlling)) return { status: \"nein\" };\n")
}

// Bytes are replaced where the parser found the value, never where the same
// text happens to occur first.
func TestSpliceIsPositional(t *testing.T) {
	code := "// früher 10000, Frist \"30d\", ms(\"30d\"), LIMIT = 10000\nconst NOTE = \"10000 30d\";\nconst LIMIT = 10000;\n" + kAgent +
		"if (when(\"a\", k.x > LIMIT)) return NOTE;\nsignal(\"x\", { timeout: ms(\"30d\") });\n"
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:a", Value: raw("15000")})
	wantCode(t, a.Code, replaceOnce(t, code, "const LIMIT = 10000;", "const LIMIT = 15000;"))
	a = apply(t, code, limits, Edit{Op: OpSetDeadline, Node: "/wait:signal x", Value: raw(`"45d"`)})
	wantCode(t, a.Code, replaceOnce(t, code, `{ timeout: ms("30d") }`, `{ timeout: ms("45d") }`))
}

// The proof is what stands between a wrong splice and the caller: each case
// hands commit a plan that does something other than it claims.
func TestProofRefusesAWrongSplice(t *testing.T) {
	code := lead(t)
	g := gen(t, code)
	at := func(s string) int { return strings.Index(code, s) }
	thr := 15000.0
	cases := []struct {
		name string
		p    *planned
	}{
		{"edits the wrong number", &planned{node: "prüfung/branch:über Limit", threshold: &thr,
			splices: []splicePart{{at(`"30d"`) + 1, at(`"30d"`) + 4, "45d"}}}},
		{"breaks the syntax", &planned{node: "prüfung/branch:über Limit", threshold: &thr,
			splices: []splicePart{{at("LIMIT = 10000"), at("LIMIT = 10000") + 5, "LIMIT ="}}}},
		{"changes a label", &planned{node: "prüfung/branch:über Limit", threshold: &thr,
			splices: []splicePart{{at("10000;"), at("10000;") + 5, "15000"}, {at(`"bezahlt"`) + 1, at(`"bezahlt"`) + 8, "gezahlt"}}}},
		{"adds a node nobody asked for", &planned{node: "prüfung/branch:über Limit", threshold: &thr,
			splices: []splicePart{{at("10000;"), at("10000;") + 5, "15000"}, {at(`stage("versand");`), at(`stage("versand");`), "notify(1);\n"}}}},
		{"drops a node", &planned{node: "prüfung/branch:über Limit", threshold: &thr,
			splices: []splicePart{{at("correlate(rechnung.id);"), at("correlate(rechnung.id);") + 22, ""}}}},
		{"does not change the value", &planned{node: "prüfung/branch:über Limit", threshold: &thr,
			splices: []splicePart{{at("10000;"), at("10000;") + 5, "10001"}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, _, err := commit(code, g, opts, c.p)
			if !errors.Is(err, ErrInternal) || !strings.Contains(err.Error(), "the edit could not be applied safely") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// "After" a folded approval is after its if. That is the approval only when a
// refusal leaves the workflow and nothing hangs on the question: otherwise the
// steps the approval is meant to guard run first.
func TestAfterAFoldedApprovalOnlyWhenTheRefusalEndsTheWorkflow(t *testing.T) {
	head := kAgent + "stage(\"a\");\nconst ok = approve(\"finance\", { b: k.b }, { ttl: ms(\"2d\") });\n"
	cases := []struct{ name, tail string }{
		{"approved arm with an else", "if (when(\"freigegeben\", ok)) { createInvoice(k); notify(k); } else { return 0; }\nreturn 1;\n"},
		{"unbraced approved arm with an else", "if (when(\"ja\", ok)) createInvoice(k); else return 0;\n"},
		{"refusal with an else", "if (when(\"abgelehnt\", !ok)) { return 0; } else { createInvoice(k); }\n"},
		{"refusal that falls through", "if (when(\"nein\", !ok)) { notify(\"abgelehnt\"); }\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code := head + c.tail
			g := gen(t, code)
			wantEdits(t, g, "a/approval:finance", `{"add_approval":{"positions":["before"]},"set_deadline":{"field":"ttl","value":"2d"}}`)
			e := Edit{Op: OpAddApproval, Node: "a/approval:finance", Position: "after", Role: "controlling", TTL: "1d", OnReject: raw("0")}
			_, err := Apply(code, opts, []Edit{e}, limits)
			var ee *EditError
			if !errors.As(err, &ee) || ee.Code != "placement" || !strings.HasPrefix(ee.Message, "A new approval cannot go after this one: the question ") ||
				!strings.HasSuffix(ee.Message, "Use position \"before\", or ask the assistant to change the workflow code.") {
				t.Fatalf("got %v", err)
			}
			e.Position = "before"
			a := apply(t, code, limits, e)
			wantCode(t, a.Code, strings.Replace(code, "const ok = approve(", `const freigabe_controlling = approve("controlling", null, { ttl: ms("1d") });`+"\n"+
				`if (when("nicht freigegeben durch controlling", !freigabe_controlling)) return 0;`+"\n"+"const ok = approve(", 1))
		})
	}
	// The one message, literally, for the first case.
	code := head + cases[0].tail
	_, err := Apply(code, opts, []Edit{{Op: OpAddApproval, Node: "a/approval:finance", Position: "after", Role: "controlling", TTL: "1d", OnReject: raw("0")}}, limits)
	wantRefusal(t, err, 0, "a/approval:finance", "placement",
		`A new approval cannot go after this one: the question "freigegeben" that follows it is not a plain refusal that ends the workflow, so an approval after it would run behind the steps it is meant to guard. Use position "before", or ask the assistant to change the workflow code.`)
}

// A throw ends the workflow like a return, and an if whose arms both leave is
// as good as a return.
func TestAfterAFoldedApprovalThatThrows(t *testing.T) {
	code := kAgent + "stage(\"a\");\nconst ok = approve(\"finance\", { b: k.b }, { ttl: ms(\"2d\") });\nif (when(\"nein\", !ok)) { notify(1); throw new Error(\"x\"); }\nnotify(2);\n"
	g := gen(t, code)
	wantEdits(t, g, "a/approval:finance", `{`+bothPositions+`,"set_deadline":{"field":"ttl","value":"2d"}}`)
}

// The proof reads the wiring: an approval drawn on the right nodes but put
// after the steps it should guard is not a correct edit.
func TestProofChecksTheWiring(t *testing.T) {
	code := kAgent + "stage(\"a\");\nconst ok = approve(\"finance\", { b: k.b }, { ttl: ms(\"2d\") });\nif (when(\"freigegeben\", ok)) { createInvoice(k); notify(k); } else { return 0; }\nreturn 1;\n"
	g := gen(t, code)
	id := "a/approval:finance"
	n := nodeByID(g, id)
	// What the editor did before the offer was narrowed: after the whole if.
	p, err := buildApproval(code, g, n, g.sites[id].ins, Edit{Op: OpAddApproval, Node: id, Position: "after", Role: "controlling", TTL: "1d", OnReject: raw("0")}, 0, limits)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = commit(code, g, opts, p)
	if !errors.Is(err, ErrInternal) || !strings.Contains(err.Error(), "is gone") {
		t.Fatalf("got %v", err)
	}
}

// A plain label with a digit that is not a recognised spelling of the old value
// names some number the diagram cannot tell from the threshold: it is not kept
// by silence.
func TestThresholdLabelWithAnUnreadableNumberNeedsALabel(t *testing.T) {
	for _, label := range []string{"über 10 Tausend", "über 10k", "über 10.000,00 €", "ab 10 TEUR", "über 9 999"} {
		code := "const LIMIT = 10000;\n" + kAgent + "if (when(" + jstr(label) + ", k.x > LIMIT)) return 1;\n"
		id := "/branch:" + label
		g := gen(t, code)
		wantEdits(t, g, id, `{"set_threshold":{"const":"LIMIT","label_required":true,"line":1,"op":">","value":10000}}`)
		_, err := Apply(code, opts, []Edit{{Op: OpSetThreshold, Node: id, Value: raw("15000")}}, limits)
		wantRefusal(t, err, 0, id, CodeAmbiguousLabel,
			"the branch label \""+label+"\" holds a number and it is not certain which one is the threshold. Pass \"label\" with the label the branch should have after the change.")
		a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: id, Value: raw("15000"), Label: "über 15 000"})
		wantCode(t, a.Code, "const LIMIT = 15000;\n"+kAgent+"if (when(\"über 15 000\", k.x > LIMIT)) return 1;\n")
	}
	// A label that is rewritten is not marked.
	g := gen(t, "const LIMIT = 10000;\n"+kAgent+"if (when(\"über 10 000\", k.x > LIMIT)) return 1;\n")
	wantEdits(t, g, "/branch:über 10 000", `{"set_threshold":{"const":"LIMIT","line":1,"op":">","value":10000}}`)
}

// What FuzzApply found: a label that is all digits and a letter.
func TestLabelRequiredIsWhatApplyAsksFor(t *testing.T) {
	code := "if (when(\"000000000A0\", A0000000() > 10)) {}\n"
	g := gen(t, code)
	wantEdits(t, g, "/branch:000000000A0", `{"set_threshold":{"label_required":true,"line":1,"op":">","value":10}}`)
	_, err := Apply(code, opts, []Edit{{Op: OpSetThreshold, Node: "/branch:000000000A0", Value: raw("11")}}, limits)
	var ee *EditError
	if !errors.As(err, &ee) || ee.Code != CodeAmbiguousLabel {
		t.Fatalf("got %v", err)
	}
	a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:000000000A0", Value: raw("11"), Label: "Grenze"})
	wantCode(t, a.Code, "if (when(\"Grenze\", A0000000() > 11)) {}\n")
}

func TestOnRejectKeysAreReadAfterDecoding(t *testing.T) {
	code := lead(t)
	edit := func(js string) Edit {
		return Edit{Op: OpAddApproval, Node: "prüfung/approval:finance", Position: "after", Role: "controlling", TTL: "2d", OnReject: raw(js)}
	}
	for _, js := range []string{`{"__proto__":1}`, `{"__proto__":1}`, `{"a":[{"b":{"__proto__":null}}]}`} {
		_, err := Apply(code, opts, []Edit{edit(js)}, limits)
		wantRefusal(t, err, 0, "prüfung/approval:finance", CodeBadOnReject, "on_reject holds the key __proto__, which a script reads differently from JSON; rename the key")
	}
	// As a value it is only text, and the keys keep the caller's order.
	a := apply(t, code, limits, edit(`{ "z": "__proto__", "a": [1, 2.50, true, null, "ä\"\\"] }`))
	if !strings.Contains(a.Code, `return {"z":"__proto__","a":[1,2.50,true,null,"ä\"\\"]};`) {
		t.Errorf("on_reject written as:\n%s", a.Code)
	}
}

func TestNegativeZeroIsABadValue(t *testing.T) {
	code := lead(t)
	_, err := Apply(code, opts, []Edit{{Op: OpSetThreshold, Node: "prüfung/branch:über Limit", Value: raw("-0")}}, limits)
	wantRefusal(t, err, 0, "prüfung/branch:über Limit", CodeBadValue, "the value -0 is not a number from 0 to 1e15; pass a plain non-negative number")
}

func TestWarningsCountLinesTheWayTheFileEndsThem(t *testing.T) {
	for _, eol := range []string{"\r", "\r\n", "\n"} {
		code := strings.ReplaceAll(lead(t), "\n", eol)
		a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "prüfung/branch:über Limit", Value: raw("15000")})
		if !reflect.DeepEqual(a.Warnings, []string{"lines 1, 16 still name 10 000; the diagram does not change comments or text"}) {
			t.Errorf("%q: warnings %q", eol, a.Warnings)
		}
	}
}

func TestStepsNameTheNodeAsTheCallerWroteIt(t *testing.T) {
	code := "const LIMIT = 10000;\n" + kAgent + "if (when(\"über 10 000\", k.x > LIMIT)) return 1;\n"
	a := apply(t, code, limits,
		Edit{Op: OpSetThreshold, Node: "/branch:über 10 000", Value: raw("20000")},
		Edit{Op: OpSetThreshold, Node: "/branch:über 20 000", Value: raw("30000")})
	if a.Steps[0].Node != "/branch:über 10 000" || a.Steps[1].Node != "/branch:über 20 000" {
		t.Errorf("steps: %+v", a.Steps)
	}
}
