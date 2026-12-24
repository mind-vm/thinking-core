package sandbox

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/mind-vm/goja"
	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/parser"
)

// stateReplacedMsg is what a script gets for `state = x`. The model's next
// move is the fix, so the message spells it out.
const stateReplacedMsg = "state cannot be replaced; set fields on it instead, e.g. state.rows = rows (state = {...} would drop everything kept so far)"

// stateShadowedMsg is what a script gets, before it runs, for declaring
// its own `state`.
const stateShadowedMsg = "this script declares its own `state`, which hides the carried one; use the global state object, e.g. state.rows = rows"

// defineState installs `state` as an accessor whose binding cannot be
// replaced; only its contents change.
//
// A plain writable global let `state = rows` silently drop everything kept
// so far, and a writable:false data property would fail just as silently in
// sloppy mode (the assignment is ignored, the script carries on believing it
// saved). A setter that throws is the one form that is loud in both modes. It
// is defined from Go, once, so it is there for every turn of a pooled
// sandbox; each turn only swaps the object the getter returns.
func (s *Sandbox) defineState() {
	rt := s.runtime
	s.stateVal = rt.NewObject()
	getter := rt.ToValue(func(goja.FunctionCall) goja.Value { return s.stateVal })
	setter := rt.ToValue(func(goja.FunctionCall) goja.Value {
		panic(rt.NewTypeError(stateReplacedMsg))
	})
	_ = rt.GlobalObject().DefineAccessorProperty("state", getter, setter, goja.FLAG_FALSE, goja.FLAG_FALSE)
}

// hydrateState parses what the previous script left. JSON.parse (the
// runtime's own, taken before any script ran) gives an ES5.1-safe round-trip.
func (s *Sandbox) hydrateState(stateJSON json.RawMessage) goja.Value {
	if len(stateJSON) > 0 && string(stateJSON) != "null" && s.parseJSON != nil {
		if v, err := s.parseJSON(goja.Undefined(), s.runtime.ToValue(string(stateJSON))); err == nil && v != nil && !goja.IsNull(v) && !goja.IsUndefined(v) {
			return v
		}
	}
	return s.runtime.NewObject()
}

// declaresState reports whether the script binds the name `state` anywhere:
// let/const/var, a function or class name, a parameter, a catch parameter,
// a destructuring target. Any such binding hides the carried state at some
// scope, and the simplest rule that cannot be argued around is to refuse all
// of them. It reads the parse tree, so `stateRows`, `obj.state` and the word
// in a string are not mistaken for one.
//
// A script that does not parse is not refused here: running it reports the
// ordinary syntax error. The wrapper is the one ExecuteTurn runs, so
// `return` at the top level parses.
func declaresState(code string) bool {
	prog, err := parser.ParseFile(nil, "", "(function(){\n"+code+"\n})()", 0)
	if err != nil {
		return false
	}
	return bindsState(reflect.ValueOf(prog), false)
}

var (
	identifierType = reflect.TypeOf(ast.Identifier{})
	bindingType    = reflect.TypeOf(ast.Binding{})
	funcLitType    = reflect.TypeOf(ast.FunctionLiteral{})
	classLitType   = reflect.TypeOf(ast.ClassLiteral{})
	catchType      = reflect.TypeOf(ast.CatchStatement{})
	paramListType  = reflect.TypeOf(ast.ParameterList{})
	propShortType  = reflect.TypeOf(ast.PropertyShort{})
	propKeyedType  = reflect.TypeOf(ast.PropertyKeyed{})
	forDeclType    = reflect.TypeOf(ast.ForDeclaration{})
)

// bindsState walks the tree reflectively: the ast package has no visitor,
// and a hand-written one would silently miss every node type added later.
// inTarget is true inside a binding target (a pattern), where an identifier
// is a declared name rather than a reference.
func bindsState(v reflect.Value, inTarget bool) bool {
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface:
		if v.IsNil() {
			return false
		}
		return bindsState(v.Elem(), inTarget)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if bindsState(v.Index(i), inTarget) {
				return true
			}
		}
		return false
	case reflect.Struct:
	default:
		return false
	}
	t := v.Type()
	field := func(name string) reflect.Value { return v.FieldByName(name) }
	isState := func(id reflect.Value) bool {
		if id.Kind() == reflect.Ptr {
			if id.IsNil() {
				return false
			}
			id = id.Elem()
		}
		return id.Type() == identifierType && id.FieldByName("Name").String() == "state"
	}
	switch t {
	case identifierType:
		return inTarget && isState(v)
	case bindingType:
		// The initializer is ordinary code: `const a = state.rows` is fine.
		return bindsState(field("Target"), true) || bindsState(field("Initializer"), false)
	case funcLitType, classLitType:
		if isState(field("Name")) {
			return true
		}
	case forDeclType:
		// for (const state of ...): the loop's own binding.
		return bindsState(field("Target"), true)
	case catchType:
		return bindsState(field("Parameter"), true) || bindsState(field("Body"), false)
	case paramListType:
		return bindsState(field("List"), false) || bindsState(field("Rest"), true)
	case propShortType:
		// `{state}` in an object literal reads state; in a pattern it declares.
		if inTarget && isState(field("Name")) {
			return true
		}
		return bindsState(field("Initializer"), false)
	case propKeyedType:
		// The key is a name, not a binding; only the value can declare.
		return bindsState(field("Value"), inTarget)
	}
	for i := 0; i < v.NumField(); i++ {
		if t.Field(i).PkgPath != "" {
			continue
		}
		if bindsState(v.Field(i), inTarget) {
			return true
		}
	}
	return false
}

// Bounds for the walk that looks for values JSON drops: state can be 4 MB,
// and the walk should not cost more than the turn it follows.
const (
	maxNoticeDepth = 6
	maxNoticeNodes = 20000
	maxNotices     = 5
)

// noticeUnsavable records a notice for each value in state that
// JSON.stringify kept as {} or dropped: a Map or Set (its entries are
// internal slots, not properties), a class instance without toJSON, a
// function. Without it the model sees the shape next turn and has to work
// out why the data is gone; the notice names the path and the fix. State is
// kept either way: this never fails the turn.
func (s *Sandbox) noticeUnsavable(val goja.Value) {
	nodes := 0
	var found []string
	var walk func(v goja.Value, path string, depth int)
	walk = func(v goja.Value, path string, depth int) {
		obj, ok := v.(*goja.Object)
		if !ok || nodes >= maxNoticeNodes {
			return
		}
		nodes++
		switch obj.ClassName() {
		case "Function":
			found = append(found, fmt.Sprintf("%s is a function; JSON cannot keep functions, so it was dropped — keep data in state, not code", path))
			return
		case "Array":
			if depth < maxNoticeDepth {
				n := int(obj.Get("length").ToInteger())
				for i := 0; i < n && nodes < maxNoticeNodes; i++ {
					walk(obj.Get(fmt.Sprint(i)), fmt.Sprintf("%s[%d]", path, i), depth+1)
				}
			}
			return
		case "Object":
		default:
			return // Date, String, Number, … have their own JSON form
		}
		if tj := obj.Get("toJSON"); tj != nil && !goja.IsUndefined(tj) {
			return
		}
		if proto := obj.Prototype(); proto != nil && proto != s.objectProto && len(obj.Keys()) == 0 {
			// goja reports a Map's class as "Object": its entries are internal
			// slots, so it is told apart by its constructor.
			name := ""
			if c := obj.Get("constructor"); c != nil && !goja.IsUndefined(c) {
				if n := c.ToObject(s.runtime).Get("name"); n != nil {
					name = n.String()
				}
			}
			switch name {
			case "Map":
				found = append(found, fmt.Sprintf("%s is a Map; it was saved as {} — use a plain object or an array of [key, value] pairs", path))
			case "Set":
				found = append(found, fmt.Sprintf("%s is a Set; it was saved as {} — use an array", path))
			case "":
				found = append(found, fmt.Sprintf("%s is a class instance with no own fields; it was saved as {} — use a plain object", path))
			default:
				found = append(found, fmt.Sprintf("%s is an instance of %s with no own fields; it was saved as {} — use a plain object", path, name))
			}
			return
		}
		if depth >= maxNoticeDepth {
			return
		}
		keys := obj.Keys()
		sort.Strings(keys)
		for _, k := range keys {
			walk(obj.Get(k), path+propPath(k), depth+1)
		}
	}
	walk(val, "state", 0)
	if len(found) > maxNotices {
		extra := len(found) - maxNotices
		found = append(found[:maxNotices], fmt.Sprintf("%d more values in state were dropped the same way", extra))
	}
	s.notices = append(s.notices, found...)
}

// propPath renders a key the way a script would write it.
func propPath(k string) string {
	ident := k != ""
	for i, r := range k {
		if !(r == '_' || r == '$' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || (i > 0 && r >= '0' && r <= '9')) {
			ident = false
		}
	}
	if ident {
		return "." + k
	}
	return "[" + fmt.Sprintf("%q", k) + "]"
}
