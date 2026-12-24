package agentloop

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/parser"
	"github.com/mind-vm/goja/token"
)

// checkTemplates finds the text that a backtick of its own cut in two and that
// still parses: `…MustCompile(`-+`)…` is one text minus another, `…`[a-z]`…` a
// tagged template. Most such scripts are syntax errors; these run, and write
// NaN into a file or throw a TypeError that names nothing the author wrote.
//
// It looks for calculations nobody writes on purpose, never at what the text
// says, so it holds for whatever language the text is in. It reports and does
// not repair: which backticks were meant as text is often ambiguous, and a wrong
// guess is a wrong file (docs/bench/09-writing-code-from-javascript.md).
// Joining with + and comparing are left alone, being what templates are for.
//
// The error has the engine's form and line count, so describeScriptError shows
// the place and gives the advice it gives for the other broken literals.
func checkTemplates(code string) error {
	if !strings.Contains(code, "`") {
		return nil
	}
	const head = "(function(){\n" // the sandbox's own wrapper: one line, see scriptLineOffset
	prog, err := parser.ParseFile(nil, "", head+code+"\n})()", 0)
	if err != nil {
		return nil // running it reports the ordinary syntax error
	}
	at, what := splitTemplate(reflect.ValueOf(prog.Body))
	if what == "" {
		return nil
	}
	before := (head + code)[:at-1] // an Idx counts from 1
	line := strings.Count(before, "\n") + 1
	col := len(before) - strings.LastIndex(before, "\n")
	return fmt.Errorf("SyntaxError: Line %d:%d this backtick ends a template literal, and the script then %s", line, col, what)
}

// splitTemplate returns the place of the first such template and what the
// script does with it. Reflective like the sandbox's walk, because the ast
// package has no visitor and a node type added later must not hide a script.
func splitTemplate(v reflect.Value) (at int, what string) {
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if v.IsNil() {
			return 0, ""
		}
		if v.Kind() == reflect.Ptr {
			switch n := v.Interface().(type) {
			case *ast.BinaryExpression:
				if arithmetic[n.Operator] {
					if t := plainTemplate(n.Left); t != nil {
						return int(t.CloseQuote), "calculates with it (" + n.Operator.String() + ")"
					}
					if t := plainTemplate(n.Right); t != nil {
						return int(t.OpenQuote), "calculates with it (" + n.Operator.String() + ")"
					}
				}
			case *ast.TemplateLiteral:
				if t := rootTemplate(n.Tag); t != nil {
					return int(t.CloseQuote), "uses it as the tag of another one"
				}
			case *ast.CallExpression:
				if t := plainTemplate(n.Callee); t != nil {
					return int(t.CloseQuote), "calls it like a function"
				}
			}
		}
		return splitTemplate(v.Elem())
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if at, what = splitTemplate(v.Index(i)); what != "" {
				return at, what
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			// DeclarationList points back at declarations the tree holds anyway.
			if f := v.Type().Field(i); !f.IsExported() || f.Name == "DeclarationList" {
				continue
			}
			if at, what = splitTemplate(v.Field(i)); what != "" {
				return at, what
			}
		}
	}
	return 0, ""
}

var arithmetic = map[token.Token]bool{
	token.MINUS: true, token.MULTIPLY: true, token.EXPONENT: true, token.SLASH: true, token.REMAINDER: true,
	token.AND: true, token.OR: true, token.EXCLUSIVE_OR: true,
	token.SHIFT_LEFT: true, token.SHIFT_RIGHT: true, token.UNSIGNED_SHIFT_RIGHT: true,
}

func plainTemplate(e ast.Expression) *ast.TemplateLiteral {
	if t, ok := e.(*ast.TemplateLiteral); ok && t.Tag == nil {
		return t
	}
	return nil
}

// rootTemplate follows a tag to what it starts with: `…`[a-z]`…` and
// `…`(a, b)`…` hang on the first text as much as `…“…` does.
func rootTemplate(e ast.Expression) *ast.TemplateLiteral {
	for {
		switch x := e.(type) {
		case *ast.TemplateLiteral:
			if x.Tag == nil {
				return x
			}
			e = x.Tag
		case *ast.BracketExpression:
			e = x.Left
		case *ast.DotExpression:
			e = x.Left
		case *ast.CallExpression:
			e = x.Callee
		default:
			return nil
		}
	}
}
