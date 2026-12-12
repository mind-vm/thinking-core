package diagram

import (
	"reflect"

	"github.com/dop251/goja/ast"
)

// walkAST visits every node under v in source order. f returns false to skip
// the children of a node. It is reflective, like the code check's walk, so a
// node type goja adds later is still visited instead of silently hiding a
// call from the diagram.
func walkAST(v reflect.Value, f func(n ast.Node) bool) {
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			walkAST(v.Elem(), f)
		}
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		if n, ok := v.Interface().(ast.Node); ok && !f(n) {
			return
		}
		walkAST(v.Elem(), f)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			walkAST(v.Index(i), f)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			// DeclarationList points back at declarations already reached
			// through the tree; following it would visit them twice.
			if !t.Field(i).IsExported() || t.Field(i).Name == "DeclarationList" {
				continue
			}
			walkAST(v.Field(i), f)
		}
	}
}

func isFunc(n ast.Node) bool {
	switch n.(type) {
	case *ast.FunctionLiteral, *ast.ArrowFunctionLiteral, *ast.ClassLiteral:
		return true
	}
	return false
}

// callsIn lists the calls evaluated by n itself, in source order. It does not
// look into function bodies: they run when something calls them, which is not
// where they are written.
func callsIn(n any) []*ast.CallExpression {
	var out []*ast.CallExpression
	walkAST(reflect.ValueOf(n), func(x ast.Node) bool {
		if isFunc(x) {
			return false
		}
		if c, ok := x.(*ast.CallExpression); ok {
			out = append(out, c)
		}
		return true
	})
	return out
}

func calleeName(c *ast.CallExpression) string {
	if id, ok := c.Callee.(*ast.Identifier); ok {
		return id.Name.String()
	}
	return ""
}

// topCall is the call a statement is "about": `x = f()`, `const x = f().y`,
// `f()`. It peels what only reads the result, so the step is drawn where the
// call is, not lost behind a property access.
func topCall(e ast.Expression) *ast.CallExpression {
	switch x := e.(type) {
	case *ast.CallExpression:
		return x
	case *ast.DotExpression:
		return topCall(x.Left)
	case *ast.BracketExpression:
		return topCall(x.Left)
	case *ast.AssignExpression:
		return topCall(x.Right)
	}
	return nil
}

// stmtExpr is the single expression a simple statement computes, if it is
// one: an expression statement, or a declaration of exactly one binding.
func stmtExpr(s ast.Statement) ast.Expression {
	switch x := s.(type) {
	case *ast.ExpressionStatement:
		return x.Expression
	case *ast.VariableStatement:
		if len(x.List) == 1 {
			return x.List[0].Initializer
		}
	case *ast.LexicalDeclaration:
		if len(x.List) == 1 {
			return x.List[0].Initializer
		}
	}
	return nil
}
