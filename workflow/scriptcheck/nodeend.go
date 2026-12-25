package scriptcheck

import (
	"unicode/utf8"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/file"
	"github.com/mind-vm/goja/unistring"
)

// NodeEnd is the end of n in the program's source, as a file.Idx a caller can
// turn into a byte offset (CodeOffset) or slice the source with. Use it in
// place of n.Idx1().
//
// goja ends an identifier at Idx + len(Name), and Name is not the source
// text: a non-ASCII name is stored as UTF-16 behind a marker and an escaped
// name (ab) as what it spells. So the end of every node that finishes on
// an identifier (a statement, an assignment, a return, a member access, ...)
// lands short of or past the real end, past the source for a name like
// A000ݥ. Idx0 is a byte offset and is right; only the identifier-derived ends
// are not.
//
// This re-derives the ends the same way goja does, down the chain of nodes
// whose Idx1 hands off to a child, but reads an identifier's extent from the
// source by decoding it until it spells Name, which is the lexer's own
// definition of where it stops. Every other end (a literal, a closing
// bracket) is goja's own.
func NodeEnd(prog *ast.Program, n ast.Node) file.Idx {
	e := &ender{src: prog.File.Source(), base: prog.File.Base()}
	return e.end(n)
}

type ender struct {
	src  string
	base int
}

// ident is where an identifier named name that starts at idx ends. When the
// source cannot be decoded into the name (a node goja synthesised, say) the
// answer is goja's own, held inside the source: slicing past it is the one
// failure the caller cannot recover from, and there is nothing to convert.
func (e *ender) ident(idx file.Idx, name unistring.String, fallback file.Idx) file.Idx {
	off := int(idx) - e.base
	if off < 0 || off > len(e.src) {
		return fallback
	}
	// Units in the name: an ASCII name is its bytes, anything else is UTF-16
	// behind a one-unit marker.
	want := len(name)
	if u := name.AsUtf16(); u != nil {
		want = len(u) - 1
	}
	got := 0
	i := off
	for got < want && i < len(e.src) {
		r, w := utf8.DecodeRuneInString(e.src[i:])
		if r == '\\' {
			v, n, ok := escape(e.src[i+1:])
			if !ok {
				break
			}
			i += 1 + n
			if v > 0xFFFF {
				got += 2
			} else {
				got++
			}
			continue
		}
		i += w
		got++
		if r > 0xFFFF {
			got++
		}
	}
	if got != want {
		if lim := file.Idx(len(e.src) + e.base); fallback > lim {
			return lim
		}
		return fallback
	}
	return file.Idx(i + e.base)
}

// escape reads the \u escape that follows a backslash: its value and how many
// bytes it takes after the backslash.
func escape(s string) (rune, int, bool) {
	if len(s) == 0 || s[0] != 'u' {
		return 0, 0, false
	}
	hex := func(c byte) (rune, bool) {
		switch {
		case '0' <= c && c <= '9':
			return rune(c - '0'), true
		case 'a' <= c && c <= 'f':
			return rune(c-'a') + 10, true
		case 'A' <= c && c <= 'F':
			return rune(c-'A') + 10, true
		}
		return 0, false
	}
	var v rune
	if len(s) > 1 && s[1] == '{' {
		for j := 2; j < len(s); j++ {
			if s[j] == '}' {
				return v, j + 1, j > 2
			}
			d, ok := hex(s[j])
			if !ok || v > utf8.MaxRune {
				return 0, 0, false
			}
			v = v<<4 | d
		}
		return 0, 0, false
	}
	if len(s) < 5 {
		return 0, 0, false
	}
	for j := 1; j < 5; j++ {
		d, ok := hex(s[j])
		if !ok {
			return 0, 0, false
		}
		v = v<<4 | d
	}
	return v, 5, true
}

func (e *ender) priv(x *ast.PrivateIdentifier) file.Idx {
	return e.ident(x.Idx+1, x.Name, x.Idx1())
}

func (e *ender) id(x *ast.Identifier) file.Idx { return e.ident(x.Idx, x.Name, x.Idx1()) }

// end follows goja's Idx1 definitions (ast/node.go) wherever one hands off to
// a child that can end on an identifier; every other node keeps goja's end.
func (e *ender) end(n ast.Node) file.Idx {
	switch x := n.(type) {
	case nil:
		return 0
	case *ast.Identifier:
		return e.id(x)
	case *ast.AssignExpression:
		return e.end(x.Right)
	case *ast.AwaitExpression:
		return e.end(x.Argument)
	case *ast.BinaryExpression:
		return e.end(x.Right)
	case *ast.ConditionalExpression:
		return e.end(x.Alternate)
	case *ast.DotExpression:
		return e.id(&x.Identifier)
	case *ast.PrivateDotExpression:
		return e.priv(&x.Identifier)
	case *ast.PrivateIdentifier:
		return e.priv(x)
	case *ast.OptionalChain:
		return e.end(x.Expression)
	case *ast.Optional:
		return e.end(x.Expression)
	case *ast.SpreadElement:
		return e.end(x.Expression)
	case *ast.FunctionLiteral:
		return e.end(x.Body)
	case *ast.ArrowFunctionLiteral:
		return e.end(x.Body)
	case *ast.ExpressionBody:
		return e.end(x.Expression)
	case *ast.NewExpression:
		if x.RightParenthesis > 0 {
			return x.RightParenthesis + 1
		}
		return e.end(x.Callee)
	case *ast.SequenceExpression:
		return e.end(x.Sequence[len(x.Sequence)-1])
	case *ast.UnaryExpression:
		if x.Postfix {
			return e.end(x.Operand) + 2
		}
		return e.end(x.Operand)
	case *ast.MetaProperty:
		return e.id(x.Property)
	case *ast.BranchStatement:
		if x.Label == nil {
			return x.Idx1()
		}
		return e.id(x.Label)
	case *ast.CaseStatement:
		return e.end(x.Consequent[len(x.Consequent)-1])
	case *ast.CatchStatement:
		return e.end(x.Body)
	case *ast.ExpressionStatement:
		return e.end(x.Expression)
	case *ast.ForInStatement:
		return e.end(x.Body)
	case *ast.ForOfStatement:
		return e.end(x.Body)
	case *ast.ForStatement:
		return e.end(x.Body)
	case *ast.IfStatement:
		if x.Alternate != nil {
			return e.end(x.Alternate)
		}
		return e.end(x.Consequent)
	case *ast.LabelledStatement:
		return e.end(x.Statement)
	case *ast.Program:
		return e.end(x.Body[len(x.Body)-1])
	case *ast.ReturnStatement:
		if x.Argument != nil {
			return e.end(x.Argument)
		}
		return x.Idx1()
	case *ast.ThrowStatement:
		return e.end(x.Argument)
	case *ast.TryStatement:
		switch {
		case x.Finally != nil:
			return e.end(x.Finally)
		case x.Catch != nil:
			return e.end(x.Catch)
		}
		return e.end(x.Body)
	case *ast.VariableStatement:
		return e.end(x.List[len(x.List)-1])
	case *ast.LexicalDeclaration:
		return e.end(x.List[len(x.List)-1])
	case *ast.WhileStatement:
		return e.end(x.Body)
	case *ast.WithStatement:
		return e.end(x.Body)
	case *ast.FunctionDeclaration:
		return e.end(x.Function)
	case *ast.ClassDeclaration:
		return e.end(x.Class)
	case *ast.Binding:
		if x.Initializer != nil {
			return e.end(x.Initializer)
		}
		return e.end(x.Target)
	case *ast.ForLoopInitializerExpression:
		return e.end(x.Expression)
	case *ast.ForLoopInitializerVarDeclList:
		return e.end(x.List[len(x.List)-1])
	case *ast.ForLoopInitializerLexicalDecl:
		return e.end(&x.LexicalDeclaration)
	case *ast.PropertyShort:
		if x.Initializer != nil {
			return e.end(x.Initializer)
		}
		return e.id(&x.Name)
	case *ast.PropertyKeyed:
		return e.end(x.Value)
	case *ast.VariableDeclaration:
		if len(x.List) > 0 {
			return e.end(x.List[len(x.List)-1])
		}
		return x.Idx1()
	case *ast.FieldDefinition:
		if x.Initializer != nil {
			return e.end(x.Initializer)
		}
		return e.end(x.Key)
	case *ast.MethodDefinition:
		return e.end(x.Body)
	case *ast.ClassStaticBlock:
		return e.end(x.Block)
	case *ast.YieldExpression:
		if x.Argument != nil {
			return e.end(x.Argument)
		}
		return x.Idx1()
	case *ast.ForDeclaration:
		return e.end(x.Target)
	case *ast.ForIntoVar:
		return e.end(x.Binding)
	case *ast.ForIntoExpression:
		return e.end(x.Expression)
	}
	return n.Idx1()
}
