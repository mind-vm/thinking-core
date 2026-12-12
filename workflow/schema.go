package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/mind-vm/thinking-core/agentloop"
)

// The output schema is a deliberately small subset of JSON Schema: type,
// properties, required, items, enum, minimum and maximum. It is checked twice
// (once by the core's answer check so the model can correct itself, once at
// delivery), and a keyword the checker does not understand would be one it
// silently never enforces. So any other keyword is refused when the
// definition is published, naming it, rather than ignored.
//
// Unlisted properties are allowed: the schema says what must be there, not
// what may not be, which keeps a model's harmless extra field from failing a
// run.
var schemaKeywords = []string{"enum", "items", "maximum", "minimum", "properties", "required", "type"}

// schemaAnnotations are accepted at any level and ignored: they describe the
// schema to a reader and cannot change which values are valid, so accepting
// them silently drops no constraint.
var schemaAnnotations = []string{"description", "title"}

var schemaTypes = []string{"array", "boolean", "integer", "null", "number", "object", "string"}

// SchemaError is the first thing a value got wrong, and where.
type SchemaError struct {
	Path    string // "$" is the whole value, "$.total" a property, "$.rows[1]" an element
	Problem string // a sentence fragment with no final period
}

func (e *SchemaError) Error() string { return e.Path + ": " + e.Problem }

// CheckOutputSchema refuses a schema this engine cannot enforce. The root
// must describe an object, because the model is told to finish with an
// object and a different root would contradict what it was shown.
func CheckOutputSchema(raw json.RawMessage) error {
	node, err := decodeSchema(raw)
	if err != nil {
		return err
	}
	if t, _ := node["type"].(string); t != "object" {
		return fmt.Errorf(`output_schema: the root must have "type": "object"`)
	}
	return checkSchemaNode(node, "$")
}

func decodeSchema(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("output_schema: not JSON: %v", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("output_schema: more than one JSON value")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("output_schema: must be a JSON object")
	}
	return m, nil
}

func checkSchemaNode(n map[string]any, path string) error {
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !contains(schemaKeywords, k) && !contains(schemaAnnotations, k) {
			return fmt.Errorf("output_schema: keyword %q at %s is not supported (supported: %s)", k, path, strings.Join(schemaKeywords, ", "))
		}
	}
	if v, ok := n["type"]; ok {
		t, isStr := v.(string)
		if !isStr || !contains(schemaTypes, t) {
			return fmt.Errorf("output_schema: type at %s must be one of %s", path, strings.Join(schemaTypes, ", "))
		}
	}
	if v, ok := n["properties"]; ok {
		props, isMap := v.(map[string]any)
		if !isMap {
			return fmt.Errorf("output_schema: properties at %s must be an object of schemas", path)
		}
		names := make([]string, 0, len(props))
		for k := range props {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			sub, isMap := props[k].(map[string]any)
			if !isMap {
				return fmt.Errorf("output_schema: %s.%s must be a schema object", path, k)
			}
			if err := checkSchemaNode(sub, path+"."+k); err != nil {
				return err
			}
		}
	}
	if v, ok := n["required"]; ok {
		list, isList := v.([]any)
		if !isList {
			return fmt.Errorf("output_schema: required at %s must be a list of property names", path)
		}
		for _, e := range list {
			if _, isStr := e.(string); !isStr {
				return fmt.Errorf("output_schema: required at %s must be a list of property names", path)
			}
		}
	}
	if v, ok := n["items"]; ok {
		sub, isMap := v.(map[string]any)
		if !isMap {
			return fmt.Errorf("output_schema: items at %s must be a schema object", path)
		}
		if err := checkSchemaNode(sub, path+"[]"); err != nil {
			return err
		}
	}
	if v, ok := n["enum"]; ok {
		if list, isList := v.([]any); !isList || len(list) == 0 {
			return fmt.Errorf("output_schema: enum at %s must be a non-empty list", path)
		}
	}
	for _, k := range []string{"minimum", "maximum"} {
		if v, ok := n[k]; ok {
			if _, isNum := v.(json.Number); !isNum {
				return fmt.Errorf("output_schema: %s at %s must be a number", k, path)
			}
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

// ValidateOutput checks a JSON document against a schema CheckOutputSchema
// accepted. The error is a *SchemaError for a document that does not match,
// and names the first problem only: a model fixes one at a time, and a long
// list costs tokens it will not read.
func ValidateOutput(schema json.RawMessage, doc string) error {
	node, err := decodeSchema(schema)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return &SchemaError{Path: "$", Problem: "the answer is not valid JSON (" + err.Error() + ")"}
	}
	if dec.More() {
		return &SchemaError{Path: "$", Problem: "the answer is more than one JSON value"}
	}
	return validateNode(node, v, "$")
}

func validateNode(n map[string]any, v any, path string) error {
	if t, ok := n["type"].(string); ok && !typeMatches(t, v) {
		return &SchemaError{Path: path, Problem: "must be " + article(t) + ", not " + jsonKind(v)}
	}
	if list, ok := n["enum"].([]any); ok {
		found := false
		for _, e := range list {
			if jsonEqual(e, v) {
				found = true
				break
			}
		}
		if !found {
			var opts []string
			for _, e := range list {
				b, _ := json.Marshal(e)
				opts = append(opts, string(b))
			}
			return &SchemaError{Path: path, Problem: "must be one of " + strings.Join(opts, ", ")}
		}
	}
	if num, ok := v.(json.Number); ok {
		f, _ := num.Float64()
		if lim, ok := n["minimum"].(json.Number); ok {
			if m, _ := lim.Float64(); f < m {
				return &SchemaError{Path: path, Problem: "must be at least " + lim.String()}
			}
		}
		if lim, ok := n["maximum"].(json.Number); ok {
			if m, _ := lim.Float64(); f > m {
				return &SchemaError{Path: path, Problem: "must be at most " + lim.String()}
			}
		}
	}
	if obj, ok := v.(map[string]any); ok {
		if req, ok := n["required"].([]any); ok {
			for _, r := range req {
				name := r.(string)
				if _, has := obj[name]; !has {
					return &SchemaError{Path: path + "." + name, Problem: "is required"}
				}
			}
		}
		if props, ok := n["properties"].(map[string]any); ok {
			names := make([]string, 0, len(props))
			for k := range props {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				if val, has := obj[k]; has {
					if err := validateNode(props[k].(map[string]any), val, path+"."+k); err != nil {
						return err
					}
				}
			}
		}
	}
	if arr, ok := v.([]any); ok {
		if items, ok := n["items"].(map[string]any); ok {
			for i, e := range arr {
				if err := validateNode(items, e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func typeMatches(t string, v any) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := n.Float64()
		return err == nil && f == math.Trunc(f) && !math.IsInf(f, 0)
	}
	return false
}

func jsonKind(v any) string {
	switch v.(type) {
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case json.Number:
		return "a number"
	}
	return "null"
}

func article(t string) string {
	if t == "array" || t == "object" || t == "integer" {
		return "an " + t
	}
	if t == "null" {
		return "null"
	}
	return "a " + t
}

// jsonEqual compares two decoded values the way JSON does: 1 and 1.0 are the
// same number.
func jsonEqual(a, b any) bool {
	if an, ok := a.(json.Number); ok {
		bn, ok := b.(json.Number)
		if !ok {
			return false
		}
		af, _ := an.Float64()
		bf, _ := bn.Float64()
		return af == bf
	}
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ab, bb)
}

// hasOutputSchema reports whether a definition declares one.
func (d Definition) hasOutputSchema() bool {
	s := bytes.TrimSpace(d.OutputSchema)
	return len(s) > 0 && string(s) != "null"
}

// sessionPrompt is the system prompt a session of this definition is created
// with. It is stored at creation, so what the model sees comes from stored
// data and a later change to the code cannot move a running session's prompt.
// Without a schema it is the definition's own text, byte for byte: the
// paragraph is opt-in, and the engine's prompt golden proves nothing else
// moved.
func (d Definition) sessionPrompt() string {
	if !d.hasOutputSchema() {
		return d.SystemPrompt
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, d.OutputSchema, "", "  "); err != nil {
		// PutDefinition refuses what does not parse; a stored value that
		// does not is shown as it is rather than hiding the paragraph.
		buf.Reset()
		buf.Write(d.OutputSchema)
	}
	return d.SystemPrompt + "\n\nFinish with answer(value), where value is a JSON object matching this schema:\n```json\n" + buf.String() + "\n```"
}

// ParseOutput is what a caller that receives this agent's answer gets: the
// text parsed as JSON and checked against the definition's schema, or an
// error saying what is wrong. Without a schema the answer is its text. It is
// the one place delivery decides, so a child's answer is judged by the same
// rule the model was corrected by.
func ParseOutput(def Definition, text string) (any, error) {
	if !def.hasOutputSchema() {
		return text, nil
	}
	if err := ValidateOutput(def.OutputSchema, text); err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		return nil, err
	}
	return v, nil
}

// answerCheck is the core's hook for a definition with a schema: the hint is
// what the model reads in the correction, so it names the path and the problem
// and nothing else.
func answerCheck(def Definition) func(ctx context.Context, in agentloop.AnswerCheckInput) (string, error) {
	if !def.hasOutputSchema() {
		return nil
	}
	return func(_ context.Context, in agentloop.AnswerCheckInput) (string, error) {
		if err := ValidateOutput(def.OutputSchema, in.Answer); err != nil {
			return "The answer must be JSON matching the output schema: " + err.Error() + ".", nil
		}
		return "", nil
	}
}

// maxAnswerCorrections is how often the model may be sent back. Two is
// enough to fix a typo'd field and few enough that a model that cannot meet
// the schema fails fast instead of spending the budget.
const maxAnswerCorrections = 2

func answerCorrectionsFor(def Definition) int {
	if !def.hasOutputSchema() {
		return 0
	}
	return maxAnswerCorrections
}
