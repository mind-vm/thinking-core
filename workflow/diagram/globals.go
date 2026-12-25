package diagram

// nonPackGlobals are the free names a call may be rooted in without being a
// pack function: what a workflow script is given besides its packs
// (workflow/wfpack.go), what the sandbox installs itself (sandbox.go,
// state.go, useroutput.go: log, print, console, text, assert, answer,
// parseUrl, done, exit, state), and what the language provides. A name in
// this set that a host pack also bound would not be reachable anyway: the
// engine refuses an effect that takes one of the sandbox's names.
var nonPackGlobals = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range []string{
		// The workflow vocabulary and its input.
		"input", "wf", "workflow", "agent", "approve", "review", "stage", "when", "all", "race", "continueAsNew", "sleep", "ms", "signal", "correlate", "version",
		// The sandbox's own, not behind the gate.
		"state", "log", "print", "console", "text", "assert", "answer", "parseUrl", "done", "exit",
		// goja's error type for Go errors, bound by the runtime. The drift test
		// (globals_test.go) holds this list to the sandbox.
		"GoError",
		// ECMAScript.
		"Object", "Function", "Array", "String", "Number", "Boolean", "Symbol", "BigInt", "Math", "Date", "RegExp",
		"JSON", "Promise", "Iterator", "Map", "Set", "WeakMap", "WeakSet", "Proxy", "Reflect", "Intl",
		"Error", "EvalError", "RangeError", "ReferenceError", "SyntaxError", "TypeError", "URIError", "AggregateError",
		"ArrayBuffer", "DataView", "Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array",
		"Int32Array", "Uint32Array", "Float16Array", "Float32Array", "Float64Array", "BigInt64Array", "BigUint64Array",
		"parseInt", "parseFloat", "isNaN", "isFinite", "encodeURIComponent", "decodeURIComponent", "encodeURI",
		"decodeURI", "escape", "unescape", "eval", "undefined", "NaN", "Infinity", "globalThis", "arguments",
	} {
		m[n] = true
	}
	return m
}()
