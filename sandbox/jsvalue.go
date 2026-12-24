package sandbox

import (
	"reflect"
	"sort"

	"github.com/mind-vm/goja"
)

// jsValue is how a host function's result reaches the script. goja wraps a
// Go map in an object that enumerates in Go's map order, which is random:
// the same result passed to JSON.stringify or Object.keys came out in a
// different order on every call. That order then lands in the prompt, and
// two runs of the same work send different text (a tape replay parts there,
// a provider's prompt cache misses). So maps become plain objects with
// sorted keys, at every depth. A copy also means a script writing to a
// result no longer writes through into the pack's own map.
//
// Everything else goes through ToValue unchanged, nil maps and slices
// included: a nil slice must still reach JS as null, as packs rely on.
func (s *Sandbox) jsValue(v any) goja.Value {
	switch x := v.(type) {
	case nil:
		return goja.Null()
	case goja.Value:
		return x
	case map[string]any:
		if x == nil {
			break
		}
		obj := s.runtime.NewObject()
		for _, k := range sortedKeys(x) {
			_ = obj.Set(k, s.jsValue(x[k]))
		}
		return obj
	case []any:
		if x == nil {
			break
		}
		items := make([]any, len(x))
		for i, e := range x {
			items[i] = s.jsValue(e)
		}
		return s.runtime.NewArray(items...)
	}
	rv := reflect.ValueOf(v)
	switch {
	case rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String && !rv.IsNil():
		keys := make([]string, 0, rv.Len())
		for _, k := range rv.MapKeys() {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		obj := s.runtime.NewObject()
		for _, k := range keys {
			_ = obj.Set(k, s.jsValue(rv.MapIndex(reflect.ValueOf(k).Convert(rv.Type().Key())).Interface()))
		}
		return obj
	case rv.Kind() == reflect.Slice && !rv.IsNil() && hasMapElems(rv.Type().Elem()):
		items := make([]any, rv.Len())
		for i := range items {
			items[i] = s.jsValue(rv.Index(i).Interface())
		}
		return s.runtime.NewArray(items...)
	}
	return s.runtime.ToValue(v)
}

// hasMapElems reports whether a slice of t needs converting element by
// element: only maps (or interfaces that may hold one) are out of order;
// a []string or []int is left to ToValue as before.
func hasMapElems(t reflect.Type) bool {
	return t.Kind() == reflect.Map || t.Kind() == reflect.Interface || t.Kind() == reflect.Slice
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
