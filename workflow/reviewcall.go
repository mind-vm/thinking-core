package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
)

// wfReview is the gated function behind review(): approve() for content a
// person may change before saying yes.
//
// It waits in its handler, as wf.signal does, and not at the gate, as
// wf.approve does. The gate knows a yes and a no; what this call returns is
// more than that (the changed text, whether the deadline passed), and a no is a
// result here and not an error the library has to recognise by its words.
// Nothing gets through unasked: the handler has no way to a result but a
// person's answer.
const wfReview = "wf.review"

// maxReviewFields bounds the fields one review may open or have confirmed. A
// person decides about them one by one.
const maxReviewFields = 20

// reviewAnswer is what the engine hands the waiting call. It is not what the
// script gets: the unchanged fields come from the call's own arguments, because
// what was stored and shown is redacted.
type reviewAnswer struct {
	Approved  bool                       `json:"approved"`
	Expired   bool                       `json:"expired,omitempty"`
	Withdrawn bool                       `json:"withdrawn,omitempty"`
	Reason    string                     `json:"reason,omitempty"`
	Edits     map[string]json.RawMessage `json:"edits,omitempty"`
}

// reviewArgs are review()'s arguments as wf.review(role, data, ttl, edit,
// confirm, plan).
func reviewArgs(c sandbox.Call) (workflowApprovalPayload, error) {
	role, data, ttl, err := approveArgs("review", c)
	if err != nil {
		return workflowApprovalPayload{}, err
	}
	fields, ok := c.Arg(1).(map[string]any)
	if !ok {
		return workflowApprovalPayload{}, fmt.Errorf("review: the data must be an object, whose fields the person sees by name, got %T", c.Arg(1))
	}
	editable, err := fieldNames("edit", c.Arg(3), fields)
	if err != nil {
		return workflowApprovalPayload{}, err
	}
	confirm, err := fieldNames("confirm", c.Arg(4), fields)
	if err != nil {
		return workflowApprovalPayload{}, err
	}
	question := "The workflow asks " + role + " to review: "
	// Named before the data and in the question itself: a yes that lets a send
	// through must not depend on a surface knowing to highlight the field.
	for i := len(confirm) - 1; i >= 0; i-- {
		name := confirm[i]
		if !textOrTexts(fields[name]) {
			return workflowApprovalPayload{}, fmt.Errorf("review: confirm names %q, which must be a text or a list of texts, such as a mail address", name)
		}
		v, err := json.Marshal(fields[name])
		if err != nil {
			return workflowApprovalPayload{}, fmt.Errorf("review: confirm: %w", err)
		}
		question = "A yes also confirms " + name + " = " + truncate(string(v), 200) + ". " + question
	}
	return withPlan("review", c, 5, workflowApprovalPayload{
		Func: "review:" + role, Class: c.Class.String(), Question: question + truncate(string(data), 400),
		Targets: []string{}, Args: data, Role: role, TTLMs: int64(ttl / time.Millisecond), Review: true, Editable: editable, Confirm: confirm,
	})
}

// fieldNames reads an option that lists fields of the data, each once.
func fieldNames(option string, arg any, fields map[string]any) ([]string, error) {
	out := []string{}
	switch list := arg.(type) {
	case nil:
	case []any:
		for _, v := range list {
			name, ok := v.(string)
			if _, there := fields[name]; !ok || !there {
				return nil, fmt.Errorf("review: %s names %v, which is not a field of the data", option, v)
			}
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	default:
		return nil, fmt.Errorf("review: %s must be a list of field names like [\"subject\", \"body\"], got %v", option, list)
	}
	if len(out) > maxReviewFields {
		return nil, fmt.Errorf("review: %s names %d fields, over the %d a review may name", option, len(out), maxReviewFields)
	}
	return out, nil
}

func textOrTexts(v any) bool {
	text := func(v any) bool { s, ok := v.(string); return ok && strings.TrimSpace(s) != "" }
	if list, ok := v.([]any); ok {
		return len(list) > 0 && !slices.ContainsFunc(list, func(v any) bool { return !text(v) })
	}
	return text(v)
}

func reviewSpec() sandbox.FuncSpec {
	spec := sandbox.FuncSpec{
		Name:  wfReview,
		Class: sandbox.Write,
		Validate: func(c sandbox.Call) error {
			_, err := reviewArgs(c)
			return err
		},
		Handler: func(c sandbox.Call) (any, error) {
			p, err := reviewArgs(c)
			if err != nil {
				return nil, err
			}
			r, ok := c.Resolved()
			if !ok || r.Kind != "answered" {
				return nil, sandbox.Suspend(sandbox.SuspendReview, p)
			}
			var a reviewAnswer
			if err := json.Unmarshal(r.Value, &a); err != nil {
				return nil, fmt.Errorf("review: the answer cannot be read: %w", err)
			}
			data := maps.Clone(c.Arg(1).(map[string]any))
			edited := []any{}
			for _, name := range slices.Sorted(maps.Keys(a.Edits)) {
				v, err := scriptValue(a.Edits[name])
				if err != nil {
					return nil, fmt.Errorf("review: the changed %s cannot be read: %w", name, err)
				}
				data[name] = v
				edited = append(edited, name)
			}
			return map[string]any{"approved": a.Approved, "data": data, "edited": edited, "expired": a.Expired, "withdrawn": a.Withdrawn, "reason": a.Reason}, nil
		},
	}
	// Pure, like wf.signal's: a driver answers the suspension.
	spec.Simulate = func(c sandbox.Call, _ *sandbox.SimState) (any, error) { return spec.Handler(c) }
	return spec
}

// scriptValue decodes a value for a script, with whole numbers as integers: a
// quantity a person changed from 5 to 6 must not come back as 6.0 in Python.
func scriptValue(raw json.RawMessage) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case json.Number:
			if i, err := x.Int64(); err == nil {
				return i
			}
			f, _ := x.Float64()
			return f
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
		case map[string]any:
			for k := range x {
				x[k] = walk(x[k])
			}
		}
		return v
	}
	return walk(v), nil
}

// checkEdits holds what a person changed against what the script allowed and
// what they were shown, and returns the fields that really differ. shown is the
// stored, redacted data.
func checkEdits(red *redact.Redactor, shown json.RawMessage, editable []string, edits map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	if len(edits) == 0 {
		return nil, nil
	}
	var was map[string]json.RawMessage
	if err := json.Unmarshal(shown, &was); err != nil {
		return nil, fmt.Errorf("the data shown for this review cannot be read: %w", err)
	}
	out := map[string]json.RawMessage{}
	size := 0
	for _, name := range slices.Sorted(maps.Keys(edits)) {
		v := edits[name]
		if !slices.Contains(editable, name) {
			return nil, invalidf("%q may not be changed in this review; open for change: %s", name, orNone(editable))
		}
		if !json.Valid(v) {
			return nil, invalidf("the changed %q is not JSON", name)
		}
		if sameJSON(string(was[name]), string(v)) {
			continue
		}
		// A text that becomes a list breaks the script somewhere behind the
		// approval, where nobody connects it with the edit.
		if a, b := rawKind(was[name]), rawKind(v); a != b && a != "null" {
			return nil, invalidf("%q is a %s and cannot become a %s", name, a, b)
		}
		for _, s := range append(collectStrings(v), string(v)) {
			if p := red.PlaceholderIn(s); p != "" {
				return nil, invalidf("%q contains %s, which stands for a value that is hidden here; leave the field as it is or write it without", name, p)
			}
		}
		if size += len(v); size > maxApproveDataBytes {
			return nil, invalidf("the changes are over the %d bytes a review may hold", maxApproveDataBytes)
		}
		out[name] = v
	}
	return out, nil
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "nothing"
	}
	return strings.Join(names, ", ")
}

func rawKind(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "null"
	}
	switch raw[0] {
	case '"':
		return "text"
	case '{':
		return "object"
	case '[':
		return "list"
	case 't', 'f':
		return "yes or no"
	case 'n':
		return "null"
	}
	return "number"
}
