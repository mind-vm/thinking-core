package scenario

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Parse reads a scenario from YAML or JSON (JSON is YAML). It is strict: an
// unknown field is an error, and the error names the field's path, because
// the author is often an assistant that fixes exactly what the message says.
// Parse does not call Validate, so a caller can parse a draft and still show
// every problem at once.
func Parse(data []byte) (*Scenario, error) {
	doc, err := yamlToValue(data)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, &Error{Msg: err.Error()}
	}
	var s Scenario
	if err := strictDecode(raw, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// strictDecode decodes raw into dst and rejects unknown fields. The path
// check runs first because encoding/json's own unknown-field error names the
// field but not where it sits.
func strictDecode(raw []byte, dst any) error {
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return &Error{Msg: err.Error()}
	}
	if err := checkShape("", generic, reflect.TypeOf(dst).Elem()); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) {
			return &Error{Path: ute.Field, Msg: "expected " + ute.Type.String() + ", got " + ute.Value}
		}
		return &Error{Msg: err.Error()}
	}
	return nil
}

var unmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

// checkShape walks the generic document next to the Go type that will receive
// it and reports the first field the type does not have. Types with their own
// UnmarshalJSON are trial-decoded so their errors get a path too.
func checkShape(path string, v any, t reflect.Type) error {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(unmarshalerType) && t != reflect.TypeOf(json.RawMessage(nil)) {
		raw, _ := json.Marshal(v)
		if err := reflect.New(t).Interface().(json.Unmarshaler).UnmarshalJSON(raw); err != nil {
			return &Error{Path: path, Msg: err.Error()}
		}
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, ok := v.(map[string]any)
		if !ok {
			return nil // a type mismatch; the decoder words it better
		}
		fields := jsonFields(t)
		for _, k := range sortedKeys(obj) {
			ft, known := fields[k]
			if !known {
				return &Error{Path: join(path, k), Msg: "unknown field"}
			}
			if err := checkShape(join(path, k), obj[k], ft); err != nil {
				return err
			}
		}
	case reflect.Map:
		obj, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		for _, k := range sortedKeys(obj) {
			if err := checkShape(join(path, k), obj[k], t.Elem()); err != nil {
				return err
			}
		}
	case reflect.Slice:
		arr, ok := v.([]any)
		if !ok || t.Elem().Kind() == reflect.Uint8 {
			return nil
		}
		for i, e := range arr {
			if err := checkShape(path+"["+strconv.Itoa(i)+"]", e, t.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}

// jsonFields lists the JSON names a struct accepts, flattening embedded
// structs the way encoding/json does. Names are matched exactly: the format
// has one spelling, and encoding/json's case folding would hide a typo.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			for k, v := range jsonFields(f.Type) {
				out[k] = v
			}
			continue
		}
		if name == "" {
			if !f.IsExported() {
				continue
			}
			name = f.Name
		}
		out[name] = f.Type
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// yamlToValue turns a YAML document into plain JSON-shaped Go values by
// walking the node tree instead of decoding into `any`. Decoding would turn an
// unquoted 2026-03-02 into a time.Time and an input of that shape would reach
// the agent as a different string; here every scalar keeps the text the author
// wrote unless it is a number, bool or null.
func yamlToValue(data []byte) (any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var root yaml.Node
	if err := dec.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &Error{Msg: "empty scenario"}
		}
		return nil, &Error{Msg: err.Error()}
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, &Error{Msg: "more than one YAML document; a scenario file holds one"}
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) != 1 {
		return nil, &Error{Msg: "empty scenario"}
	}
	return nodeValue("", root.Content[0])
}

func nodeValue(path string, n *yaml.Node) (any, error) {
	switch n.Kind {
	case yaml.AliasNode:
		return nodeValue(path, n.Alias)
	case yaml.MappingNode:
		out := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode {
				return nil, &Error{Path: path, Msg: fmt.Sprintf("line %d: a key must be a plain string", k.Line)}
			}
			if _, dup := out[k.Value]; dup {
				return nil, &Error{Path: join(path, k.Value), Msg: fmt.Sprintf("line %d: duplicate key", k.Line)}
			}
			v, err := nodeValue(join(path, k.Value), n.Content[i+1])
			if err != nil {
				return nil, err
			}
			out[k.Value] = v
		}
		return out, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for i, c := range n.Content {
			v, err := nodeValue(path+"["+strconv.Itoa(i)+"]", c)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!null":
			return nil, nil
		case "!!bool":
			var b bool
			if err := n.Decode(&b); err != nil {
				return nil, &Error{Path: path, Msg: err.Error()}
			}
			return b, nil
		case "!!int":
			var i int64
			if err := n.Decode(&i); err == nil {
				return i, nil
			}
			var f float64
			if err := n.Decode(&f); err != nil {
				return nil, &Error{Path: path, Msg: err.Error()}
			}
			return f, nil
		case "!!float":
			var f float64
			if err := n.Decode(&f); err != nil {
				return nil, &Error{Path: path, Msg: err.Error()}
			}
			return f, nil
		default: // !!str, !!timestamp and anything custom keep their text
			return n.Value, nil
		}
	}
	return nil, &Error{Path: path, Msg: "unsupported YAML node"}
}

// strictObject decodes an object into dst, rejecting unknown fields. Custom
// unmarshalers use it so their nested objects are as strict as the rest.
func strictObject(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func isObject(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) > 0 && bytes.TrimSpace(raw)[0] == '{'
}

func isArray(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) > 0 && bytes.TrimSpace(raw)[0] == '['
}

// UnmarshalJSON accepts `approve`, {decision, reason, role}, or a list of
// either.
func (a *ApprovalAnswers) UnmarshalJSON(raw []byte) error {
	if isArray(raw) {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		a.Repeat = false
		a.Each = make([]ApprovalAnswer, 0, len(items))
		for i, it := range items {
			one, err := parseApprovalAnswer(it)
			if err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
			a.Each = append(a.Each, one)
		}
		return nil
	}
	one, err := parseApprovalAnswer(raw)
	if err != nil {
		return err
	}
	a.Repeat = true
	a.Each = []ApprovalAnswer{one}
	return nil
}

func (a ApprovalAnswers) MarshalJSON() ([]byte, error) {
	if a.Repeat && len(a.Each) == 1 {
		return json.Marshal(a.Each[0])
	}
	return json.Marshal(a.Each)
}

func parseApprovalAnswer(raw json.RawMessage) (ApprovalAnswer, error) {
	var out ApprovalAnswer
	if isObject(raw) {
		return out, strictObject(raw, &out)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return out, errors.New("expected approve, deny, expire, withdraw, an object or a list")
	}
	out.Decision = s
	return out, nil
}

// UnmarshalJSON accepts {match, answer} or a bare value that answers whatever
// is asked next. An object counts as the long form only when it has a `match`
// or `answer` key, so a literal object answer still works.
func (a *AskAnswer) UnmarshalJSON(raw []byte) error {
	if isObject(raw) {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil {
			return err
		}
		_, hasMatch := probe["match"]
		_, hasAnswer := probe["answer"]
		if hasMatch || hasAnswer {
			var long struct {
				Match  string          `json:"match"`
				Answer json.RawMessage `json:"answer"`
			}
			if err := strictObject(raw, &long); err != nil {
				return err
			}
			if !hasAnswer {
				return errors.New("a match needs an answer")
			}
			a.Match, a.Answer = long.Match, long.Answer
			return nil
		}
	}
	a.Match, a.Answer = "", append(json.RawMessage(nil), raw...)
	return nil
}

func (a AskAnswer) MarshalJSON() ([]byte, error) {
	if a.Match == "" {
		return a.Answer, nil
	}
	return json.Marshal(map[string]any{"match": a.Match, "answer": a.Answer})
}

// UnmarshalJSON accepts a call name or {call, roles, reason_contains}.
func (a *ApprovalExpect) UnmarshalJSON(raw []byte) error {
	if isObject(raw) {
		type plain ApprovalExpect
		var p plain
		if err := strictObject(raw, &p); err != nil {
			return err
		}
		*a = ApprovalExpect(p)
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return errors.New("expected a call name or {call, roles, reason_contains}")
	}
	*a = ApprovalExpect{Call: s}
	return nil
}

func (a ApprovalExpect) MarshalJSON() ([]byte, error) {
	if len(a.Roles) == 0 && a.ReasonContains == "" {
		return json.Marshal(a.Call)
	}
	type plain ApprovalExpect
	return json.Marshal(plain(a))
}

// UnmarshalJSON accepts {name: {…}}, a subset of the call's first argument
// (sendEmail takes one object), or the long {call, args, target, contains, count}.
func (e *EffectExpect) UnmarshalJSON(raw []byte) error {
	if !isObject(raw) {
		return errors.New("expected {name: {…}} or {call, args, target, contains, count}")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return err
	}
	if _, long := probe["call"]; long {
		var c CallExpect
		if err := strictObject(raw, &c); err != nil {
			return err
		}
		*e = EffectExpect{CallExpect: c}
		return nil
	}
	if len(probe) != 1 {
		return errors.New("the short form has exactly one key, the function name; use {call, args, …} for more")
	}
	for name, sub := range probe {
		*e = EffectExpect{CallExpect: CallExpect{Call: name, Args: []json.RawMessage{sub}}, Short: true}
	}
	return nil
}

func (e EffectExpect) MarshalJSON() ([]byte, error) {
	if e.Short && len(e.Args) == 1 {
		return json.Marshal(map[string]json.RawMessage{e.Call: e.Args[0]})
	}
	return json.Marshal(e.CallExpect)
}
