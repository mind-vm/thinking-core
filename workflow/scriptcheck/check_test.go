package scriptcheck

import (
	"encoding/json"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestAllowed(t *testing.T) {
	for name, code := range map[string]string{
		"state use":             "state.n = (state.n || 0) + 1;\nlog(state.n);",
		"class constructor":     "class A { constructor(){ this.x = 1 } get(){ return this.x } }\nanswer(new A().get());",
		"object key":            "const o = { constructor: 1, eval: 2, Function: 3 };\nlog(o);",
		"computed on object":    "const o = {key: 1}; const k = 'key';\nlog(o['key'], o[k]);",
		"this in method":        "const o = { a: 1, f() { return this['a']; } };\nlog(o.f());",
		"this in function":      "function F(){ this['x'] = 1 }\nlog(typeof F);",
		"regex":                 "const r = /eval\\(.*\\)/g;\nlog('a'.replace(r, ''));",
		"template":              "const s = `eval Function constructor ${1+1}`;\nlog(s);",
		"string mentions":       "log('eval(x)', \"globalThis.constructor\");",
		"top-level return":      "if (state.done) { return 1 }\nanswer(2);",
		"property named eval":   "const o = {}; o.eval = 1; log(o.eval);",
		"instanceof Function":   "log(function(){} instanceof Function);",
		"typeof Function":       "log(typeof Function);",
		"parse error":           "const = ;",
		"arrow keeps this":      "const xs = [1,2].map(x => x * 2);\nlog(xs);",
		"empty":                 "",
		"comment mentions eval": "// never call eval\nlog(1);",
	} {
		t.Run(name, func(t *testing.T) {
			if err := Check(code); err != nil {
				t.Fatalf("rejected: %v", err)
			}
		})
	}
}

func TestRejected(t *testing.T) {
	for name, tc := range map[string]struct{ code, want string }{
		"eval call":             {"eval('1+1')", "eval"},
		"eval alias":            {"const e = eval;\ne('1')", "eval"},
		"eval shorthand":        {"const eval2 = {eval};", "eval"},
		"indirect eval":         {"(0, eval)('1')", "eval"},
		"Function call":         {"Function('return 1')()", "Function"},
		"new Function":          {"new Function('return 1')()", "Function"},
		"globalThis":            {"globalThis.x = 1", "globalThis"},
		"globalThis alias":      {"const g = globalThis;", "globalThis"},
		"dot constructor":       {"(function(){}).constructor('return 1')()", "constructor"},
		"string constructor":    {"''.constructor.constructor('return 1')()", "constructor"},
		"computed constructor":  {"const f = ()=>1;\nf['constructor']('x')", "constructor"},
		"template constructor":  {"const f = ()=>1;\nf[`constructor`]('x')", "constructor"},
		"dot __proto__":         {"const o = {};\no.__proto__.x = 1", "__proto__"},
		"computed __proto__":    {"const o = {};\no['__proto__'].x = 1", "__proto__"},
		"optional chain":        {"const f = ()=>1;\nf?.constructor", "constructor"},
		"this computed":         {"const k = 'x';\nlog(this[k])", "this"},
		"this computed literal": {"log(this['x'])", "this"},
		"this in arrow":         {"const k = 'x';\nconst f = () => this[k];", "this"},
		"inside nested fn":      {"function f(){ return eval('1') }", "eval"},
		"inside class":          {"class A { m(){ return Function('x') } }", "Function"},
	} {
		t.Run(name, func(t *testing.T) {
			err := Check(tc.code)
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

// The line in the message must be the script's own, not the wrapper's.
func TestRejectedNamesTheScriptLine(t *testing.T) {
	err := Check("log(1);\nlog(2);\neval('x')")
	if err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("want a line 3 error, got %v", err)
	}
}

// A script that parses as bare code but mentions a top-level return must
// be judged in the form the sandbox runs it in.
func TestParsesInsideTheFunctionWrapper(t *testing.T) {
	if err := Check("return eval"); err == nil {
		t.Fatal("return eval accepted")
	}
}

// The check must never reject what the sandbox's own golden scripts do: a
// false positive costs the agent a turn on a perfectly good script. The
// corpus is every script the repository itself ships as an example of what
// a model writes.
func TestNoFalsePositivesOnShippedScripts(t *testing.T) {
	root := filepath.Join("..", "..")
	var scripts []string

	fence := regexp.MustCompile("(?s)```(?:javascript|js)\\n(.*?)```")
	fromText := func(s string) {
		for _, m := range fence.FindAllStringSubmatch(s, -1) {
			scripts = append(scripts, m[1])
		}
	}

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "workflow", ".claude", "site":
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".md":
			b, _ := os.ReadFile(path)
			fromText(string(b))
		case ".json":
			if !strings.Contains(path, "testdata") {
				return nil
			}
			b, _ := os.ReadFile(path)
			var v any
			if json.Unmarshal(b, &v) == nil {
				var visit func(any)
				visit = func(v any) {
					switch x := v.(type) {
					case string:
						fromText(x)
					case []any:
						for _, e := range x {
							visit(e)
						}
					case map[string]any:
						for _, e := range x {
							visit(e)
						}
					}
				}
				visit(v)
			}
		case ".go":
			// Scripts live in Go tests and the scripted bench as string
			// literals: a ```javascript fence, or the argument of a js(...)
			// helper that adds the fence itself.
			fset := token.NewFileSet()
			f, err := goparser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return nil
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "js" && len(x.Args) == 1 {
						if lit, ok := x.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if s, err := strconv.Unquote(lit.Value); err == nil {
								scripts = append(scripts, s)
							}
						}
					}
				case *ast.BasicLit:
					if x.Kind == token.STRING {
						if s, err := strconv.Unquote(x.Value); err == nil {
							fromText(s)
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The browser-side examples are not sandbox scripts, but they are the
	// largest body of real JavaScript here, so they test the parser's
	// reach too (not the wrapper: they are parsed as function bodies).
	for _, p := range []string{"examples/blocks/web/src/run.js", "examples/blocks-tabler/static/app.js"} {
		if b, err := os.ReadFile(filepath.Join(root, p)); err == nil {
			scripts = append(scripts, string(b))
		}
	}

	// A floor, so the walk silently finding nothing (a moved directory)
	// cannot turn this into a test that passes for the wrong reason.
	if len(scripts) < 30 {
		t.Fatalf("only %d scripts found, the corpus walk is broken", len(scripts))
	}
	for i, s := range scripts {
		if err := Check(s); err != nil {
			t.Errorf("script %d rejected: %v\n%s", i, err, s)
		}
	}
	t.Logf("checked %d scripts", len(scripts))
}

// The walk is reflective, so every kind of node goja can parse has to pass
// through it without a panic: one that escaped would take a worker down.
func TestBroadSyntaxDoesNotPanic(t *testing.T) {
	for name, code := range map[string]string{
		"generator":         "function* g(){ yield 1; yield* [2] }\nlog([...g()]);",
		"async":             "async function f(){ await 1 }\nconst h = async () => { await f() };",
		"labels":            "outer: for (let i=0;i<2;i++){ for(;;){ continue outer } }",
		"destructuring":     "const {a = 1, b: {c = 2} = {}, ...rest} = state;\nconst [x = 1, , y, ...zs] = [1,2,3];\nlog(a,c,rest,x,y,zs);",
		"spread":            "const f = (...args) => Math.max(...args);\nlog(f(...[1,2]), {...state});",
		"accessors":         "const o = { get a(){ return 1 }, set a(v){}, ['k'+1]: 2 };\nlog(o.a);",
		"optional":          "log(state?.a?.b, state.f?.(1), state?.[0]);",
		"tagged":            "const t = (s, ...v) => s.raw.join('');\nlog(t`a${1}b`);",
		"regex flags":       "log(/a+/gi.test('A'), 'x'.replace(/(?<n>x)/u, '$<n>'));",
		"for in of":         "for (const k in state) log(k);\nfor (const v of [1]) log(v);",
		"switch":            "switch (state.n) { case 1: log(1); break; default: log(2) }",
		"try":               "try { throw new Error('x') } catch ({message}) { log(message) } finally { log('f') }",
		"class fields":      "class A { x = 1; static y = 2; #p = 3; static { A.z = 4 } get p(){ return this.#p } static s(){ return A.y } }\nlog(new A().p);",
		"exponent":          "log(2 ** 3, (-2) ** 2);",
		"nullish assign":    "state.a ??= 1; state.b ||= 2; state.c &&= 3;",
		"do while":          "let i = 0; do { i++ } while (i < 3);\nwhile (i--) {}",
		"comma conditional": "const z = (1, 2) ? 'a' : 'b';\nlog(z, typeof z, void 0, delete state.q);",
		"new target":        "function F(){ return new.target }\nlog(new F());",
		"bigint":            "log(10n ** 2n);",
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panicked: %v", r)
				}
			}()
			_ = check(code)
		})
	}
}
