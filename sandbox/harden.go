package sandbox

import "github.com/mind-vm/goja"

// harden closes the routes from a script to compiling code out of a string.
//
// ScriptCheck and every other rule applied to a script's source see only the
// text the model wrote. eval, Function and the .constructor of any function
// turn a string built at run time into code that no check ever read, so one
// `(function(){}).constructor("...")` would void them all. Nothing in this
// repo needs them: require, modules and skills compile from Go.
//
// The stubs throw ordinary, catchable errors that say what to do instead: a
// refusal should cost the model one turn, not a mystery.
func (s *Sandbox) harden() {
	rt := s.runtime

	evalStub := rt.ToValue(func(goja.FunctionCall) goja.Value {
		panic(rt.NewTypeError("eval is disabled in this sandbox: write the code directly in your script."))
	})
	// Non-writable and non-configurable, so `eval = realEval` or a delete
	// cannot undo it, and non-enumerable so it is not mistaken for a stray
	// global by resetGlobals (it is in baseKeys regardless).
	_ = rt.GlobalObject().DefineDataProperty("eval", evalStub, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)

	fnProto := rt.Get("Function").ToObject(rt).Get("prototype").ToObject(rt)
	stub := rt.ToValue(func(goja.ConstructorCall) *goja.Object {
		panic(rt.NewTypeError("Function constructor is disabled in this sandbox: write the function directly."))
	}).ToObject(rt)
	// Sharing the prototype keeps `fn instanceof Function` true.
	_ = stub.DefineDataProperty("prototype", fnProto, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	_ = rt.GlobalObject().DefineDataProperty("Function", stub, goja.FLAG_TRUE, goja.FLAG_FALSE, goja.FLAG_FALSE)

	lock := func(proto *goja.Object) {
		_ = proto.DefineDataProperty("constructor", stub, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	lock(fnProto)
	// Generators and async functions each have their own constructor (the
	// GeneratorFunction family), reachable from any instance. They are
	// fetched from compiled literals; a form this goja version cannot
	// compile is skipped, since a script could not write it either.
	for _, src := range []string{
		"Object.getPrototypeOf(function*(){})",
		"Object.getPrototypeOf(async function(){})",
		"Object.getPrototypeOf(async function*(){})",
	} {
		if v, err := rt.RunString(src); err == nil {
			if o, ok := v.(*goja.Object); ok {
				lock(o)
			}
		}
	}
}
