package diagram

import (
	"encoding/json"
	"strings"
	"testing"
)

// The schema in testdata is a copy of Flowit's, which lives in a private
// repository we do not depend on. These two pins make an accidental
// replacement (the wrong file, an edited file) a failing test rather than a
// silently weaker check.
func TestSchemaCopyIsFlowits(t *testing.T) {
	var s struct {
		ID    string `json:"$id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(readFile(t, "testdata/flowit.schema.json"), &s); err != nil {
		t.Fatal(err)
	}
	if s.ID != "https://raw.githubusercontent.com/mind-vm/flowit/main/schema/flowit.schema.json" || s.Title != "FlowJSON" {
		t.Fatalf("not Flowit's schema: %+v", s)
	}
	if !strings.HasPrefix(string(readFile(t, "testdata/SOURCE")), "flowit@a804ac8") {
		t.Fatal("testdata/SOURCE must name the Flowit commit the copy is from")
	}
}

func TestLeadExampleValidatesAgainstFlowit(t *testing.T) {
	if err := validate(t, diagramJSON(t, gen(t, lead(t)))); err != nil {
		t.Fatal(err)
	}
}

// The validator must be able to say no, or the test above proves nothing.
func TestSchemaRejectsBrokenDocuments(t *testing.T) {
	good := diagramJSON(t, gen(t, lead(t)))
	mutate := func(f func(m map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(good, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		b, _ := json.Marshal(m)
		return b
	}
	cases := map[string][]byte{
		"no position":    mutate(func(m map[string]any) { delete(m["nodes"].([]any)[0].(map[string]any), "position") }),
		"version 2":      mutate(func(m map[string]any) { m["version"] = 2 }),
		"extra root key": mutate(func(m map[string]any) { m["meta"] = map[string]any{} }),
		"extra edge key": mutate(func(m map[string]any) { m["edges"].([]any)[0].(map[string]any)["handle"] = "x" }),
	}
	for name, raw := range cases {
		if err := validate(t, raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
