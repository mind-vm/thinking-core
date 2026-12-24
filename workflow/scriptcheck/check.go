// Package scriptcheck rejects scripts that reach for the ways out of the
// sandbox before any of them runs.
//
// The sandbox already stubs eval and Function and freezes the prototypes, so
// this is the second line, not the first: it exists so that an attempt costs
// the model one turn with an error that says what to do, instead of a
// runtime TypeError it may try to route around, and so that the attempt is
// visible as a refused script rather than a thrown one. It is a syntactic
// check by design. It does not try to prove a script safe; a script that
// builds the name "constructor" from pieces gets past it and meets the
// runtime stubs instead.
package scriptcheck

import (
	"fmt"
	"reflect"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/parser"
)

// prefix and suffix are the sandbox's own wrapper (sandbox.wrapIIFE). The
// script is parsed inside it because that is the form it runs in: a bare
// `return` is legal there and `this` is the function's, and parsing the
// script as a Program would get both wrong. The one line the prefix adds is
// taken off the line numbers reported.
const (
	prefix = "(function(){\n"
	suffix = "\n})()"
)

// Check returns an error naming the first forbidden construct in code, or nil.
// A script that does not parse is returned as fine: the sandbox fails it at
// run time with a syntax error the model already knows how to read, and a
// second, different message for the same mistake would only confuse.
func Check(code string) (err error) {
	// The check is the second line and the runtime stubs the first, so
	// failing open on a bug of our own (the walk is reflective, and goja's
	// AST may grow fields it cannot read) is right; a panic here would take
	// the whole worker and every phase in flight down with it.
	defer func() {
		if recover() != nil {
			err = nil
		}
	}()
	return check(code)
}

// check is Check without the safety net, so a test can see a panic that
// Check would swallow.
func check(code string) error {
	prog, err := parser.ParseFile(nil, "", prefix+code+suffix, 0)
	if err != nil {
		return nil
	}
	c := &checker{prog: prog}
	// The wrapper is the one function whose `this` is the script's own, so
	// the walk starts at its body instead of meeting it as a function.
	body, ok := wrapperBody(prog)
	if !ok {
		return nil
	}
	c.walk(reflect.ValueOf(body), false)
	return c.err
}

func wrapperBody(prog *ast.Program) (*ast.BlockStatement, bool) {
	if len(prog.Body) != 1 {
		return nil, false
	}
	st, ok := prog.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, false
	}
	call, ok := st.Expression.(*ast.CallExpression)
	if !ok {
		return nil, false
	}
	fn, ok := call.Callee.(*ast.FunctionLiteral)
	if !ok {
		return nil, false
	}
	return fn.Body, true
}

type checker struct {
	prog *ast.Program
	err  error
}

func (c *checker) reject(idx int, format string, args ...any) {
	if c.err != nil {
		return
	}
	line := c.prog.File.Position(idx).Line - 1
	c.err = fmt.Errorf("line %d: %s", line, fmt.Sprintf(format, args...))
}

// nested is true once inside a function or class of the script's own, where
// `this` is something the script built and not the sandbox's.
func (c *checker) walk(v reflect.Value, nested bool) {
	if c.err != nil || !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if v.IsNil() {
			return
		}
		if v.Kind() == reflect.Ptr {
			if c.node(v.Interface(), &nested) {
				return
			}
		}
		c.walk(v.Elem(), nested)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			c.walk(v.Index(i), nested)
		}
	case reflect.Struct:
		if id, ok := v.Interface().(ast.Identifier); ok {
			c.ident(&id)
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			// DeclarationList repeats statements the body already holds.
			if v.Type().Field(i).Name == "DeclarationList" {
				continue
			}
			c.walk(v.Field(i), nested)
		}
	}
}

// node applies the rules to the nodes they concern and reports whether it
// walked the children itself.
func (c *checker) node(n any, nested *bool) bool {
	switch x := n.(type) {
	case *ast.Identifier:
		c.ident(x)
		return true
	case *ast.FunctionLiteral:
		// Arrow functions are not here on purpose: they take `this` from
		// the scope around them.
		c.walk(reflect.ValueOf(x.ParameterList), true)
		c.walk(reflect.ValueOf(x.Body), true)
		return true
	case *ast.ClassLiteral:
		c.walk(reflect.ValueOf(x.SuperClass), *nested)
		for _, el := range x.Body {
			c.walk(reflect.ValueOf(el), true)
		}
		return true
	case *ast.MethodDefinition:
		if !x.Computed {
			c.walk(reflect.ValueOf(x.Body), true)
			return true
		}
	case *ast.FieldDefinition:
		if !x.Computed {
			c.walk(reflect.ValueOf(x.Initializer), true)
			return true
		}
	case *ast.PropertyKeyed:
		// {constructor: 1} is a key, not a lookup.
		if !x.Computed {
			c.walk(reflect.ValueOf(x.Value), *nested)
			return true
		}
	case *ast.DotExpression:
		c.member(int(x.Identifier.Idx), string(x.Identifier.Name))
		c.walk(reflect.ValueOf(x.Left), *nested)
		return true
	case *ast.BracketExpression:
		if name, ok := literalKey(x.Member); ok {
			c.member(int(x.Idx0()), name)
		}
		if _, this := x.Left.(*ast.ThisExpression); this && !*nested {
			c.reject(int(x.Idx0()), "this[...] is not available at the top of a script: "+
				"`this` is not an object you can index here. Keep values in `state` or in a variable of your own.")
		}
		c.walk(reflect.ValueOf(x.Left), *nested)
		c.walk(reflect.ValueOf(x.Member), *nested)
		return true
	case *ast.CallExpression:
		c.callee(x.Callee)
	case *ast.NewExpression:
		c.callee(x.Callee)
	}
	return false
}

func (c *checker) ident(id *ast.Identifier) {
	switch id.Name {
	case "eval":
		c.reject(int(id.Idx), "eval is not available: write the code directly in your script instead of building it as a string.")
	case "globalThis":
		c.reject(int(id.Idx), "globalThis is not available: keep values in `state` or in variables of your own.")
	}
}

func (c *checker) callee(e ast.Expression) {
	if id, ok := e.(*ast.Identifier); ok && id.Name == "Function" {
		c.reject(int(id.Idx), "the Function constructor is not available: write the function directly, as `function f(){...}` or an arrow function.")
	}
}

func (c *checker) member(idx int, name string) {
	switch name {
	case "constructor":
		c.reject(idx, ".constructor is not available: it leads to the Function constructor. Call the function or build the object directly, and use `class` if you need instances.")
	case "__proto__":
		c.reject(idx, ".__proto__ is not available: use Object.create or Object.getPrototypeOf if you need to inspect a prototype, or copy the fields you need.")
	}
}

// literalKey reads the property name out of a computed access whose key is
// written out: o['constructor'] and o[`constructor`] are the same lookup as
// o.constructor and must not be a way around it.
func literalKey(e ast.Expression) (string, bool) {
	switch k := e.(type) {
	case *ast.StringLiteral:
		return string(k.Value), true
	case *ast.TemplateLiteral:
		if k.Tag == nil && len(k.Expressions) == 0 && len(k.Elements) == 1 {
			return string(k.Elements[0].Parsed), true
		}
	}
	return "", false
}
