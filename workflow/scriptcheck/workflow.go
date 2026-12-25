package scriptcheck

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/mind-vm/goja/ast"
	"github.com/mind-vm/goja/file"
	"github.com/mind-vm/goja/parser"
	"github.com/mind-vm/goja/token"
)

// asyncPrefix is prefix with the one word that lets `await` parse. It has the
// same length in lines, so a position in one is a position in the other.
const asyncPrefix = "(async function(){\n"

// builtins are the workflow functions the diagram generator reads out of the
// AST by name (Fachkonzept §20.1). Every rule below exists so that a name
// seen in the tree is the call that runs: an alias, a shadow or a value passed
// around would make the drawn diagram and the executed workflow disagree,
// and the customer would have approved a picture of something else.
var builtins = map[string]bool{
	"agent": true, "approve": true, "review": true, "stage": true, "when": true,
	"all": true, "race": true, "continueAsNew": true, "ms": true, "signal": true,
	"correlate": true, "version": true,
}

// reserved names belong to agent scripts or to machinery a workflow must not
// touch; each says what to do instead, because the model that reaches for
// them has the agent-script habit.
var reserved = map[string]string{
	"globalThis": "builtins are called only by name, as `agent(...)`; the global object is a way to reach them under another name",
	"answer":     "a workflow ends with `return value`, not answer()",
	"done":       "a workflow ends with `return value`, not done()",
	"exit":       "a workflow ends with `return value`, not exit()",
	"state":      "a workflow is rerun from the top and replays its calls from the cache, so keep values in variables; it has no `state`",
	"call":       "call a gated function directly, as `createInvoice(k)`; there is no call()",
}

// CheckWorkflow returns an error naming the first rule a workflow script
// breaks, or nil. agents is the set of agent names the definition declares.
//
// Unlike Check it is a gate, not a second line: a script it passes is one the
// diagram can be derived from, so it refuses what it cannot read, including a
// script that does not parse (a workflow is never run to see the error) and a
// panic of its own, which fails closed.
func CheckWorkflow(code string, agents map[string]bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the workflow could not be checked (internal error: %v)", r)
		}
	}()
	return checkWorkflow(code, agents)
}

// ParseWorkflow parses code in the wrapper a workflow runs in and returns the
// program and the body of the wrapper function. The diagram generator reads
// the same tree the check judged, so the two cannot disagree on what a
// script contains; a position in the program is a position in code once
// the one line the wrapper adds is taken off Line.
func ParseWorkflow(code string) (*ast.Program, *ast.BlockStatement, error) {
	prog, perr := parser.ParseFile(nil, "", prefix+code+suffix, 0)
	if perr != nil {
		// `await` is a plain identifier outside an async function, so the
		// first parse reports a confusing "unexpected identifier". Reparse
		// as async to say what is actually wrong.
		var aerr error
		prog, aerr = parser.ParseFile(nil, "", asyncPrefix+code+suffix, 0)
		if aerr != nil {
			return nil, nil, syntaxError(perr)
		}
	}
	body, ok := wrapperBody(prog)
	if !ok {
		return nil, nil, fmt.Errorf("the workflow could not be checked: unexpected program shape")
	}
	return prog, body, nil
}

// CodeOffset is the byte offset in the author's code of a position in the
// program ParseWorkflow returned. The wrapper's first line is a different
// length for the plain and the async parse, so the offset is read off the
// program's own source rather than assumed; a caller that splices code by an
// AST span (the counter-tests) would otherwise cut at the wrong byte once a
// script uses await.
func CodeOffset(prog *ast.Program, idx file.Idx) int {
	src := prog.File.Source()
	nl := strings.IndexByte(src, '\n')
	return int(idx) - 1 - (nl + 1)
}

func checkWorkflow(code string, agents map[string]bool) error {
	prog, body, err := ParseWorkflow(code)
	if err != nil {
		return err
	}
	c := &wfChecker{
		prog: prog, agents: agents,
		stageOK: map[*ast.CallExpression]bool{}, contOK: map[*ast.CallExpression]bool{},
		thunkOK: map[*ast.CallExpression]bool{},
	}
	for _, st := range body.List {
		if es, ok := st.(*ast.ExpressionStatement); ok {
			if call, ok := es.Expression.(*ast.CallExpression); ok && calleeName(call) == "stage" {
				c.stageOK[call] = true
			}
		}
	}
	c.walk(reflect.ValueOf(body))
	return c.err
}

func syntaxError(err error) error {
	if list, ok := err.(parser.ErrorList); ok && len(list) > 0 {
		return fmt.Errorf("line %d: syntax error: %s. Fix the syntax; a workflow that does not parse cannot be drawn or run.",
			list[0].File.Position(list[0].Offset).Line-1, list[0].Message)
	}
	return fmt.Errorf("syntax error: %v", err)
}

type wfChecker struct {
	prog   *ast.Program
	agents map[string]bool
	err    error
	// depth counts the functions the walk is inside: calls that suspend must
	// run at depth 0 (or as an all/race thunk), because the diagram reads a
	// function body as "code", not as a step.
	depth int
	// noBranch is above 0 inside the right operand of ||, && and ??, where a
	// waiting call would be a branch the diagram cannot label.
	noBranch int
	// The three sets hold calls a parent construct has already vouched for;
	// a builtin call found outside its set is somewhere it must not be.
	stageOK, contOK, thunkOK map[*ast.CallExpression]bool
}

func (c *wfChecker) reject(idx file.Idx, format string, args ...any) {
	if c.err != nil {
		return
	}
	line := c.prog.File.Position(int(idx)).Line - 1
	c.err = fmt.Errorf("line %d: %s", line, fmt.Sprintf(format, args...))
}

// calleeName is the name of a call made directly by identifier, else "".
func calleeName(call *ast.CallExpression) string {
	if id, ok := call.Callee.(*ast.Identifier); ok {
		return string(id.Name)
	}
	return ""
}

func isWhen(e ast.Expression) bool {
	call, ok := e.(*ast.CallExpression)
	return ok && calleeName(call) == "when"
}

func literalString(e ast.Expression) bool {
	switch k := e.(type) {
	case *ast.StringLiteral:
		return true
	case *ast.TemplateLiteral:
		return k.Tag == nil && len(k.Expressions) == 0
	}
	return false
}

func (c *wfChecker) walk(v reflect.Value) {
	if c.err != nil || !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if v.IsNil() {
			return
		}
		if v.Kind() == reflect.Ptr && c.node(v.Interface()) {
			return
		}
		c.walk(v.Elem())
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			c.walk(v.Index(i))
		}
	case reflect.Struct:
		if id, ok := v.Interface().(ast.Identifier); ok {
			c.ident(&id)
			return
		}
		for i := 0; i < v.NumField(); i++ {
			name := v.Type().Field(i).Name
			if !v.Type().Field(i).IsExported() || name == "DeclarationList" {
				continue
			}
			c.walk(v.Field(i))
		}
	}
}

// node applies the rules to the nodes they concern and reports whether it
// walked the children itself.
func (c *wfChecker) node(n any) bool {
	switch x := n.(type) {
	case *ast.Identifier:
		c.ident(x)
		return true
	case *ast.StringLiteral:
		// A name written as a string reaches the same functions through
		// globalThis[...] or a computed key.
		if strings.Contains(x.Value.String(), libraryPrefix) {
			c.reject(x.Idx, "a string that contains %s is not available in a workflow: names starting with it belong to the workflow library.", libraryPrefix)
		}
		return true
	case *ast.AwaitExpression:
		c.reject(x.Await, "await is not available: every call in a workflow waits by itself. Write `const k = agent(\"name\", input);` without await.")
		return true
	case *ast.YieldExpression:
		c.reject(x.Yield, "yield is not available: a workflow is a plain function. Remove the generator.")
		return true
	case *ast.FunctionLiteral:
		if x.Async || x.Generator {
			c.reject(x.Function, "async functions and generators are not available in a workflow: every call waits by itself. Write a plain function.")
			return true
		}
		c.fn(func() {
			c.walk(reflect.ValueOf(x.Name))
			c.walk(reflect.ValueOf(x.ParameterList))
			c.walk(reflect.ValueOf(x.Body))
		})
		return true
	case *ast.ArrowFunctionLiteral:
		if x.Async {
			c.reject(x.Start, "async functions are not available in a workflow: every call waits by itself. Remove `async`.")
			return true
		}
		c.fn(func() {
			c.walk(reflect.ValueOf(x.ParameterList))
			c.walk(reflect.ValueOf(x.Body))
		})
		return true
	case *ast.DotExpression:
		// .agent is a property, not the builtin; a property of the library's
		// own names is the same function reached another way.
		if strings.HasPrefix(string(x.Identifier.Name), libraryPrefix) {
			c.reject(x.Identifier.Idx, "%s is a name the workflow library keeps for itself: names starting with %s are not available in a workflow.", x.Identifier.Name, libraryPrefix)
			return true
		}
		c.walk(reflect.ValueOf(x.Left))
		return true
	case *ast.PropertyKeyed:
		if !x.Computed {
			c.walk(reflect.ValueOf(x.Value))
			return true
		}
	case *ast.MethodDefinition:
		if !x.Computed {
			c.walk(reflect.ValueOf(x.Body))
			return true
		}
	case *ast.FieldDefinition:
		if !x.Computed {
			c.fn(func() { c.walk(reflect.ValueOf(x.Initializer)) })
			return true
		}
	case *ast.WithStatement:
		c.reject(x.With, "with is not available: it can rebind any name, including the builtins, at run time. Use plain variables.")
		return true
	case *ast.ThisExpression:
		// Refused everywhere, not only at the top: scripts are not strict, so
		// `this` in any plain function called without a receiver -- including
		// a method taken off its object, `const f = o.m; f()` -- is the global
		// object, and `g.agent(...)` on it is a builtin call the diagram reads
		// as a property access.
		c.reject(x.Idx, "`this` is not available in a workflow: in a function called on its own it is the global object, which would reach the builtins under another name. Builtins are called only by name, as `agent(...)`; pass values as arguments instead.")
		return true
	case *ast.BracketExpression:
		if name, ok := literalKey(x.Member); ok && builtins[name] {
			c.reject(x.Idx0(), "[%q] reaches a workflow builtin by lookup. Builtins are called only by name, as `%s(...)`.", name, name)
			return true
		}
	case *ast.ObjectPattern:
		for _, p := range x.Properties {
			if k, ok := p.(*ast.PropertyKeyed); ok {
				name, lit := literalKey(k.Key)
				if id, isID := k.Key.(*ast.Identifier); isID && !k.Computed {
					name, lit = string(id.Name), true
				}
				if lit && builtins[name] {
					c.reject(k.Key.Idx0(), "destructuring %q pulls a workflow builtin out of an object. Builtins are called only by name, as `%s(...)`.", name, name)
					return true
				}
			}
		}
	case *ast.BinaryExpression:
		if x.Operator == token.LOGICAL_OR || x.Operator == token.LOGICAL_AND || x.Operator == token.COALESCE {
			c.walk(reflect.ValueOf(x.Left))
			c.noBranch++
			c.walk(reflect.ValueOf(x.Right))
			c.noBranch--
			return true
		}
	case *ast.AssignExpression:
		// The parser reports `a ||= b` with the plain operator, as `a || (a = b)`.
		if x.Operator == token.LOGICAL_OR || x.Operator == token.LOGICAL_AND || x.Operator == token.COALESCE {
			c.walk(reflect.ValueOf(x.Left))
			c.noBranch++
			c.walk(reflect.ValueOf(x.Right))
			c.noBranch--
			return true
		}
	case *ast.LabelledStatement:
		c.walk(reflect.ValueOf(x.Statement))
		return true
	case *ast.BranchStatement:
		return true
	case *ast.IfStatement:
		c.branch(x.Test, "if")
	case *ast.SwitchStatement:
		c.branch(x.Discriminant, "switch")
	case *ast.ConditionalExpression:
		c.branch(x.Test, "?:")
	case *ast.ReturnStatement:
		if call, ok := x.Argument.(*ast.CallExpression); ok && calleeName(call) == "continueAsNew" && c.depth == 0 {
			c.contOK[call] = true
		}
	case *ast.CallExpression:
		return c.call(x)
	}
	return false
}

func (c *wfChecker) fn(walk func()) {
	c.depth++
	walk()
	c.depth--
}

// branch requires the label the diagram shows on the edge; the condition
// itself cannot be turned into words reliably (§20.2).
func (c *wfChecker) branch(test ast.Expression, kind string) {
	if !isWhen(test) {
		c.reject(test.Idx0(), "the condition of %s must be written as when(\"label\", condition), for example `%s (when(\"amount over 10000\", k.amount > 10000))`. The label is what the customer reads on the diagram.", kind, kind)
	}
}

// libraryPrefix marks the names the workflow library keeps for itself
// (__wfBegin, __wfBranch, ...). The branch log that coverage is read from is
// written by them, so a script that could call one could forge what its run
// covered.
const libraryPrefix = "__wf"

func (c *wfChecker) ident(id *ast.Identifier) {
	name := string(id.Name)
	if strings.HasPrefix(name, libraryPrefix) {
		c.reject(id.Idx, "%s is a name the workflow library keeps for itself: names starting with %s are not available in a workflow. Use another name.", name, libraryPrefix)
		return
	}
	if builtins[name] {
		c.reject(id.Idx, "%s is a workflow builtin and can only be called by name, as `%s(...)`. Do not assign it, pass it as a value, or declare something with the same name; the diagram is read from these calls.", name, name)
		return
	}
	if why, ok := reserved[name]; ok {
		c.reject(id.Idx, "%s is not available in a workflow: %s.", name, why)
	}
}

func (c *wfChecker) call(x *ast.CallExpression) bool {
	name := calleeName(x)
	if !builtins[name] {
		return false
	}
	at := x.Idx0()
	switch name {
	case "agent", "approve", "review", "stage", "when", "signal":
		if len(x.ArgumentList) == 0 || !literalString(x.ArgumentList[0]) {
			c.reject(at, "the first argument of %s() must be a string written out, as `%s(\"name\"...)`, not a variable or an expression. The diagram is built from the script text, so it needs the name there.", name, name)
			return true
		}
	}
	switch name {
	case "agent":
		n := stringValue(x.ArgumentList[0])
		if !c.agents[n] {
			c.reject(at, "agent(%q) names an agent this workflow does not declare. Declared: %s. Add it to the workflow's agents or fix the name.", n, declared(c.agents))
			return true
		}
		c.suspending(x, name)
	case "approve":
		c.suspending(x, name)
	case "review":
		if len(x.ArgumentList) < 2 {
			c.reject(at, "review() takes a role and the data the person reads: review(\"sales\", { subject, body }, { edit: [\"body\"] }).")
			return true
		}
		c.suspending(x, name)
	case "signal":
		c.signal(x)
		if c.err != nil {
			return true
		}
	case "when":
		if len(x.ArgumentList) != 2 {
			c.reject(at, "when() takes a label and a condition: when(\"label\", condition).")
			return true
		}
	case "stage":
		if !c.stageOK[x] {
			c.reject(at, "stage() must be a statement of its own at the top level of the script, not inside if, loops, functions or expressions. Each stage is a section of the diagram, so move it out.")
			return true
		}
		if len(x.ArgumentList) != 1 {
			c.reject(at, "stage() takes exactly one argument: stage(\"name\").")
			return true
		}
	case "correlate":
		// Not a step of the diagram, so it may stand anywhere a call may,
		// helpers included, and its key is data (an invoice number), not text
		// the diagram needs. Only the shape is fixed.
		if len(x.ArgumentList) != 1 {
			c.reject(at, "correlate() takes exactly one argument, the key an outside system will address this instance by: correlate(invoice.id).")
			return true
		}
	case "version":
		// Like correlate(), not a step of the diagram: a read of the number
		// this run started with, fit for any condition, helper included.
		if len(x.ArgumentList) != 0 {
			c.reject(at, "version() takes no arguments: it is the definition version this run started with, as in when(\"new from v3\", version() >= 3).")
			return true
		}
	case "continueAsNew":
		if !c.contOK[x] {
			c.reject(at, "continueAsNew(...) must be written as `return continueAsNew(input)` directly in the script, not inside a function or as part of another expression. It ends this run and starts the next, so nothing may follow it.")
			return true
		}
		if len(x.ArgumentList) != 1 {
			c.reject(at, "continueAsNew() takes exactly one argument, the next input: return continueAsNew(next).")
			return true
		}
	case "all", "race":
		if c.depth > 0 {
			c.reject(at, "%s() must be called at the top level of the script, not inside a function, and not inside another all/race. Move it out; run nested steps one after the other.", name)
			return true
		}
		c.suspending(x, name)
		if c.err == nil {
			c.parallel(x, name)
		}
	}
	if c.err != nil {
		return true
	}
	for _, a := range x.ArgumentList {
		c.walk(reflect.ValueOf(a))
	}
	return true
}

// suspending enforces that a call that waits is a step of the script, which
// the diagram can place, and not hidden in a helper that may run anywhere,
// any number of times.
func (c *wfChecker) suspending(x *ast.CallExpression, name string) {
	if c.noBranch > 0 {
		c.reject(x.Idx0(), "%s() cannot be the right side of ||, && or ??: whether it runs depends on the left side, a branch the diagram cannot label. Write `if (when(\"label\", condition)) { ... }` instead.", name)
		return
	}
	if c.depth > 0 && name == "signal" {
		c.reject(x.Idx0(), "signal() cannot be called inside a function, and it is not a branch of all()/race(): the wait belongs to the instance. Call it at the top level of the script.")
		return
	}
	if c.depth > 0 && !c.thunkOK[x] {
		c.reject(x.Idx0(), "%s() cannot be called inside a function. Call it at the top level of the script, or as the single call of an all([...]) / race([...]) thunk, as in `() => %s(...)`.", name, name)
	}
}

// parallel checks all/race: an array literal of single-call arrow thunks, so
// each branch of the diagram is one named call.
func (c *wfChecker) parallel(x *ast.CallExpression, name string) {
	at := x.Idx0()
	if len(x.ArgumentList) < 1 || len(x.ArgumentList) > 2 {
		c.reject(at, "%s() takes an array of thunks and optionally options: %s([() => agent(\"a\", x), () => agent(\"b\", x)], {timeout: ms(\"1h\")}).", name, name)
		return
	}
	arr, ok := x.ArgumentList[0].(*ast.ArrayLiteral)
	if !ok {
		c.reject(at, "the first argument of %s() must be an array written out, as `%s([() => f(), () => g()])`, not a variable. The diagram draws one branch per element.", name, name)
		return
	}
	for _, el := range arr.Value {
		arrow, ok := el.(*ast.ArrowFunctionLiteral)
		var call *ast.CallExpression
		if ok {
			if eb, isExpr := arrow.Body.(*ast.ExpressionBody); isExpr {
				call, _ = eb.Expression.(*ast.CallExpression)
			}
		}
		if !ok || call == nil || len(arrow.ParameterList.List) > 0 || arrow.ParameterList.Rest != nil {
			idx := at
			if el != nil {
				idx = el.Idx0()
			}
			c.reject(idx, "every element of %s([...]) must be an arrow function with no parameters and a single call as its body, as `() => agent(\"name\", input)`. Put anything else before the %s() call.", name, name)
			return
		}
		if calleeName(call) == "signal" {
			c.reject(call.Idx0(), "signal() cannot be a branch of %s(): a branch is one agent, and the wait for a signal belongs to the instance, not to a group. Call signal() before or after the %s().", name, name)
			return
		}
		if n := calleeName(call); n == "all" || n == "race" {
			c.reject(call.Idx0(), "%s() cannot be nested inside another all/race. Run the inner steps one after the other.", n)
			return
		}
		c.thunkOK[call] = true
	}
}

func stringValue(e ast.Expression) string {
	switch k := e.(type) {
	case *ast.StringLiteral:
		return string(k.Value)
	case *ast.TemplateLiteral:
		if len(k.Elements) == 1 {
			return string(k.Elements[0].Parsed)
		}
	}
	return ""
}

func declared(agents map[string]bool) string {
	var names []string
	for n, ok := range agents {
		if ok {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "(none)"
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// signalName is what a signal may be called. It is the name an outside system
// sends, so it is kept to characters that are safe in a URL and in a log line.
var signalName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// signal checks signal(name, {timeout}): the name written out (the publish
// reads it from the text, and a name that is only known at run time could not
// be declared), the options as an object with nothing but timeout, and a call
// that is a step of the script.
func (c *wfChecker) signal(x *ast.CallExpression) {
	at := x.Idx0()
	if n := stringValue(x.ArgumentList[0]); !signalName.MatchString(n) {
		c.reject(at, "the signal name %q must be 1 to 64 letters, digits, '_', '.' or '-', as `signal(\"zahlungseingang\")`. It is what the sender calls it.", n)
		return
	}
	if len(x.ArgumentList) > 2 {
		c.reject(at, "signal() takes one or two arguments: signal(\"name\") or signal(\"name\", {timeout: ms(\"30d\")}).")
		return
	}
	if len(x.ArgumentList) == 2 {
		obj, ok := x.ArgumentList[1].(*ast.ObjectLiteral)
		if ok {
			for _, p := range obj.Value {
				switch k := p.(type) {
				case *ast.PropertyKeyed:
					key, lit := literalKey(k.Key)
					if id, isID := k.Key.(*ast.Identifier); isID && !k.Computed {
						key, lit = string(id.Name), true
					}
					ok = ok && lit && !k.Computed && key == "timeout"
				case *ast.PropertyShort:
					ok = ok && string(k.Name.Name) == "timeout"
				default:
					ok = false
				}
			}
		}
		if !ok {
			c.reject(x.ArgumentList[1].Idx0(), "the second argument of signal() is an options object written out, with timeout as its only key: signal(\"name\", {timeout: ms(\"30d\")}).")
			return
		}
	}
	c.suspending(x, "signal")
}

// Signals returns the names the script waits for, sorted, each once. It is what
// a publish stores next to the version, so that a sender can be told at the
// door that a name is not one the workflow ever waits for. The list is never
// nil. A script that does not parse has no list: CheckWorkflow says why.
func Signals(code string) ([]string, error) {
	_, body, err := ParseWorkflow(code)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.Interface, reflect.Ptr:
			if v.IsNil() {
				return
			}
			if call, ok := v.Interface().(*ast.CallExpression); ok && calleeName(call) == "signal" && len(call.ArgumentList) > 0 {
				seen[stringValue(call.ArgumentList[0])] = true
			}
			walk(v.Elem())
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i))
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() && v.Type().Field(i).Name != "DeclarationList" {
					walk(v.Field(i))
				}
			}
		}
	}
	walk(reflect.ValueOf(body))
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}
