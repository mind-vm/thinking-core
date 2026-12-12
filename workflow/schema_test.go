package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const invoiceSchema = `{
  "type": "object",
  "required": ["total", "currency"],
  "properties": {
    "total": {"type": "number", "minimum": 0, "maximum": 1000000},
    "currency": {"enum": ["EUR", "CHF"]},
    "lines": {"type": "array", "items": {"type": "object", "required": ["qty"], "properties": {"qty": {"type": "integer", "minimum": 1}}}},
    "note": {"type": "string"},
    "ok": {"type": "boolean"},
    "extra": {"type": "null"}
  }
}`

func TestValidateOutput_Table(t *testing.T) {
	for _, tc := range []struct {
		name, doc, want string // want is the SchemaError text; "" is valid
	}{
		{"valid", `{"total": 12.5, "currency": "EUR"}`, ""},
		{"extra property allowed", `{"total": 1, "currency": "CHF", "zzz": [1]}`, ""},
		{"all types", `{"total": 0, "currency": "EUR", "lines": [{"qty": 2}], "note": "x", "ok": true, "extra": null}`, ""},
		{"not json", `total is 5`, "$: the answer is not valid JSON"},
		{"two values", `{"total":1,"currency":"EUR"} {}`, "$: the answer is more than one JSON value"},
		{"not an object", `[1]`, "$: must be an object, not an array"},
		{"missing required", `{"total": 1}`, "$.currency: is required"},
		{"first required wins", `{}`, "$.total: is required"},
		{"wrong type", `{"total": "12", "currency": "EUR"}`, "$.total: must be a number, not a string"},
		{"below minimum", `{"total": -1, "currency": "EUR"}`, "$.total: must be at least 0"},
		{"above maximum", `{"total": 1000001, "currency": "EUR"}`, "$.total: must be at most 1000000"},
		{"enum", `{"total": 1, "currency": "USD"}`, `$.currency: must be one of "EUR", "CHF"`},
		{"nested path", `{"total": 1, "currency": "EUR", "lines": [{"qty": 1}, {"qty": 0}]}`, "$.lines[1].qty: must be at least 1"},
		{"integer rejects fraction", `{"total": 1, "currency": "EUR", "lines": [{"qty": 1.5}]}`, "$.lines[0].qty: must be an integer, not a number"},
		{"integer accepts 2.0", `{"total": 1, "currency": "EUR", "lines": [{"qty": 2.0}]}`, ""},
		{"items type", `{"total": 1, "currency": "EUR", "lines": "none"}`, "$.lines: must be an array, not a string"},
		{"boolean", `{"total": 1, "currency": "EUR", "ok": "yes"}`, "$.ok: must be a boolean, not a string"},
		{"null", `{"total": 1, "currency": "EUR", "extra": 0}`, "$.extra: must be null, not a number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOutput(json.RawMessage(invoiceSchema), tc.doc)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("accepted %s, want %q", tc.doc, tc.want)
			case tc.want != "" && !strings.HasPrefix(err.Error(), tc.want):
				t.Fatalf("error %q, want prefix %q", err, tc.want)
			}
			var se *SchemaError
			if err != nil && !errors.As(err, &se) {
				t.Fatalf("%T is not a *SchemaError", err)
			}
		})
	}
}

func TestCheckOutputSchema_RefusesWhatItCannotEnforce(t *testing.T) {
	for _, tc := range []struct{ name, schema, want string }{
		{"ok", invoiceSchema, ""},
		{"pattern", `{"type":"object","properties":{"a":{"type":"string","pattern":"^x"}}}`, `keyword "pattern" at $.a is not supported`},
		{"additionalProperties", `{"type":"object","additionalProperties":false}`, `keyword "additionalProperties" at $ is not supported`},
		{"in items", `{"type":"object","properties":{"a":{"type":"array","items":{"oneOf":[]}}}}`, `keyword "oneOf" at $.a[] is not supported`},
		{"annotations", `{"type":"object","title":"T","description":"x","properties":{"a":{"type":"string","description":"d","title":"t"}}}`, ""},
		{"examples is still refused", `{"type":"object","properties":{"a":{"type":"string","examples":[1]}}}`, `keyword "examples"`},
		{"root not object", `{"type":"array"}`, `the root must have "type": "object"`},
		{"root no type", `{"properties":{}}`, `the root must have "type": "object"`},
		{"bad type", `{"type":"object","properties":{"a":{"type":"text"}}}`, "type at $.a must be one of"},
		{"required not list", `{"type":"object","required":"a"}`, "required at $ must be a list"},
		{"empty enum", `{"type":"object","properties":{"a":{"enum":[]}}}`, "enum at $.a must be a non-empty list"},
		{"minimum string", `{"type":"object","properties":{"a":{"minimum":"1"}}}`, "minimum at $.a must be a number"},
		{"not json", `{`, "not JSON"},
		{"array", `[]`, "must be a JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckOutputSchema(json.RawMessage(tc.schema))
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestParseOutput(t *testing.T) {
	plain := Definition{ID: "p"}
	if v, err := ParseOutput(plain, "not json at all"); err != nil || v != "not json at all" {
		t.Fatalf("no schema: %v %v, want the text", v, err)
	}
	def := Definition{ID: "s", OutputSchema: json.RawMessage(invoiceSchema)}
	v, err := ParseOutput(def, `{"total": 3, "currency": "EUR"}`)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := v.(map[string]any); !ok || m["currency"] != "EUR" {
		t.Fatalf("parsed = %#v", v)
	}
	if _, err := ParseOutput(def, `{"total": "x", "currency": "EUR"}`); err == nil {
		t.Fatal("an answer that does not match was delivered")
	}
}

func TestSessionPrompt_ParagraphOnlyWithASchema(t *testing.T) {
	plain := Definition{SystemPrompt: "You help."}
	if got := plain.sessionPrompt(); got != "You help." {
		t.Fatalf("without a schema the prompt moved: %q", got)
	}
	withNull := Definition{SystemPrompt: "You help.", OutputSchema: json.RawMessage("null")}
	if got := withNull.sessionPrompt(); got != "You help." {
		t.Fatalf("a null schema added the paragraph: %q", got)
	}
	d := Definition{SystemPrompt: "You help.", OutputSchema: json.RawMessage(`{"type":"object"}`)}
	want := "You help.\n\nFinish with answer(value), where value is a JSON object matching this schema:\n```json\n{\n  \"type\": \"object\"\n}\n```"
	if got := d.sessionPrompt(); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestPutDefinition_OutputSchema(t *testing.T) {
	r := newRig(t, nil)
	ctx := t.Context()
	put := func(d Definition) error {
		_, err := r.eng.PutDefinition(ctx, r.tenant.ID, d)
		return err
	}
	if err := put(Definition{ID: "a", Model: "m", OutputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string","format":"date"}}}`)}); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), `"format"`) {
		t.Fatalf("unsupported keyword: %v", err)
	}
	if err := put(Definition{ID: "w", Kind: KindWorkflow, Code: "return 1;", OutputSchema: json.RawMessage(`{"type":"object"}`)}); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), "belongs to an agent") {
		t.Fatalf("workflow with a schema: %v", err)
	}
	// Stored compact, read back as written, and null is no schema.
	d, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "ok", Model: "m", OutputSchema: json.RawMessage("{ \"type\": \"object\" }")})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.eng.GetDefinition(ctx, r.tenant.ID, "ok", d.Version)
	if err != nil || string(got.OutputSchema) != `{"type":"object"}` {
		t.Fatalf("stored %q (%v)", got.OutputSchema, err)
	}
	d2, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "none", Model: "m", OutputSchema: json.RawMessage("null")})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.eng.GetDefinition(ctx, r.tenant.ID, "none", d2.Version); got.hasOutputSchema() {
		t.Fatalf("null was stored as a schema: %q", got.OutputSchema)
	}
}

var updateSchemaGolden = flag.Bool("update-schema-golden", false, "rewrite testdata/schema_prompt.golden.json")

const schemaGoldenPath = "testdata/schema_prompt.golden.json"

const orderSchema = `{"type":"object","required":["total"],"properties":{"total":{"type":"number"}}}`

// What a model sees under a schema, through a real engine run with one
// correction: the system prompt carries the paragraph, and the second request
// carries the correction step. The first answer is wrong on purpose.
func TestSchemaPromptIsGolden(t *testing.T) {
	r := newRig(t, nil,
		fakellm.Script(`answer({total: "12"})`),
		fakellm.Script(`answer({total: 12})`))
	d, err := r.eng.PutDefinition(t.Context(), r.tenant.ID, Definition{
		ID: "orders", Model: "m", SystemPrompt: "You are a careful clerk.", Packs: []string{"markdown"},
		OutputSchema: json.RawMessage(orderSchema),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.start(d.ID, "hello")
	r.waitStatus(ag.ID, StatusCompleted, wait)

	var bodies []json.RawMessage
	for _, b := range r.llm.Requests() {
		bodies = append(bodies, json.RawMessage(b))
	}
	if len(bodies) != 2 {
		t.Fatalf("%d model calls, want 2 (answer, correction)", len(bodies))
	}
	got, err := json.MarshalIndent(bodies, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *updateSchemaGolden {
		if err := os.WriteFile(schemaGoldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(schemaGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("what a model sees under a schema changed; if on purpose, rerun with -update-schema-golden and review the diff\n got: %s\nwant: %s", got, want)
	}
	for _, s := range []string{"Finish with answer(value), where value is a JSON object matching this schema:", "The answer must be JSON matching the output schema: $.total: must be a number, not a string."} {
		if !bytes.Contains(got, []byte(strings.ReplaceAll(s, `"`, `\"`))) && !bytes.Contains(got, []byte(s)) {
			t.Errorf("the model never saw %q", s)
		}
	}
}

// The simulator must end where the engine ends: the same definition and the
// same three wrong answers complete in both.
func TestSchemaExhausted_EngineAndSimulationAgree(t *testing.T) {
	sim := schemaSim(t, "schema_exhausted.yaml")
	bad := fakellm.Script(`answer({total: "12"})`)
	r := newRig(t, nil, bad, bad, bad)
	d, err := r.eng.PutDefinition(t.Context(), r.tenant.ID, draftOf(t, loadSim(t, "schema_exhausted.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.start(d.ID, "hello")
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if string(got.Status) != sim.Status {
		t.Fatalf("engine ended %s, simulation %s", got.Status, sim.Status)
	}
}

// Past two corrections the core accepts the answer with a warning; the run
// still ends, and ParseOutput is what refuses it at delivery.
func TestSchemaCorrectionLimit(t *testing.T) {
	bad := fakellm.Script(`answer({total: "x"})`)
	r := newRig(t, nil, bad, bad, bad)
	d, err := r.eng.PutDefinition(t.Context(), r.tenant.ID, Definition{ID: "orders", Model: "m", OutputSchema: json.RawMessage(orderSchema)})
	if err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.start(d.ID, "hello")
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if n := len(r.llm.Requests()); n != 3 {
		t.Fatalf("%d model calls, want 3: the answer and two corrections", n)
	}
	if _, err := ParseOutput(d, `{"total":"x"}`); err == nil {
		t.Fatal("delivery accepted the answer")
	}
}

func schemaSim(t *testing.T, file string) scenario.Result {
	t.Helper()
	return wfRun(t, newSimRig(t), file)
}

func TestSimulateSchema_Corrected(t *testing.T) {
	res := schemaSim(t, "schema_corrected.yaml")
	if res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("status %s failure %q expect %+v", res.Status, res.Failure, res.Expect)
	}
	if res.Model.Calls != 2 {
		t.Fatalf("model calls = %d, want 2", res.Model.Calls)
	}
}

func TestSimulateSchema_Exhausted(t *testing.T) {
	res := schemaSim(t, "schema_exhausted.yaml")
	if res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("status %s failure %q expect %+v", res.Status, res.Failure, res.Expect)
	}
	if res.Model.Calls != 3 {
		t.Fatalf("model calls = %d, want 3: the answer and two corrections", res.Model.Calls)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "$.total") {
		t.Fatalf("warnings = %q: the author must see what is wrong", res.Warnings)
	}
}
