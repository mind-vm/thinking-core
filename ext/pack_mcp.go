package ext

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/mind-vm/thinking-core/sandbox"
)

// MCPTool is one tool an MCP server offers, reduced to what the pack
// needs. It is this package's own type rather than the SDK's so ext
// carries no MCP dependency: the module that does speak the protocol
// (ext/mcp) converts into it.
type MCPTool struct {
	Name        string
	Description string

	// InputSchema is the tool's JSON Schema for its arguments, used only
	// to render the TypeScript declaration the model reads. Nothing is
	// validated client-side; the server rejects bad arguments itself.
	InputSchema map[string]any

	// ReadOnly is the server's annotations.readOnlyHint. It is a hint
	// from the server, not a guarantee — see MCPConfig.IgnoreReadOnlyHint.
	ReadOnly bool
}

// MCPResult is what one tools/call returned, already flattened.
type MCPResult struct {
	// Text is the text content blocks joined with newlines. Non-text
	// blocks (images, audio) are the session's to describe or drop; the
	// sandbox has nowhere to put bytes.
	Text string

	// Structured is the result's structuredContent, nil when absent. It
	// wins over Text because a server that bothered to return both means
	// the structured form to be the data and the text a rendering of it.
	Structured any

	// IsError is the protocol's isError flag: the tool ran and failed.
	// Text then carries the reason, which the model gets as an exception.
	IsError bool
}

// MCPSession is the slice of an MCP client the pack needs. Implementing
// it over the official SDK is ext/mcp's job; a test implements it with a
// map.
type MCPSession interface {
	ListTools(ctx context.Context) ([]MCPTool, error)
	CallTool(ctx context.Context, name string, args map[string]any) (MCPResult, error)
}

// MCPConfig configures MCPPack. The zero value is usable.
type MCPConfig struct {
	// Description is the skillList() one-liner. Defaults to a generic
	// line naming the server.
	Description string

	// InlineTools is how many tools get their full declaration in the
	// system prompt; above it the prompt carries one catalog line per
	// tool and skillGet("mcp/<server>") returns the declarations. Zero
	// uses 12. A server can offer hundreds of tools, and the prompt is
	// paid for on every turn.
	InlineTools int

	// IgnoreReadOnlyHint treats every tool as a side effect, whatever the
	// server claims. Use it for a server you do not trust: the hint is
	// the server's own word, and a hostile one can mark a destructive
	// tool read-only to skip the permission gate.
	IgnoreReadOnlyHint bool
}

func (c MCPConfig) inlineTools() int {
	if c.InlineTools <= 0 {
		return 12
	}
	return c.InlineTools
}

// maxCatalogLines bounds the catalog in the prompt. Past it the model is
// told how many more exist and pointed at skillGet; a thousand-line
// prompt is the failure the catalog form exists to avoid.
const maxCatalogLines = 40

var mcpServerRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// MCPPack exposes an MCP server's tools as functions inside the sandbox:
// require('mcp/<serverName>') returns one synchronous function per tool,
// camelCased, taking a single arguments object. This is the "code mode"
// pattern ADR-0004 describes — a script chains several tool calls and
// keeps the intermediate results in variables, instead of paying a model
// round-trip (and the tokens of every intermediate result) per call.
//
// Tools are listed once, here, at build time. A server whose tool set
// changes mid-session is not followed; the next sandbox build sees it.
//
// A call returns the result's structured content when the server sent
// any, else its text — parsed when it is a JSON object or array, a string
// otherwise. Scalars are deliberately left as strings: "12345678901234567890"
// or "007" parsed as numbers would be silently wrong. A result flagged
// isError throws an Error carrying the server's text, so a script can
// catch it and try something else.
//
// Every tool is one gated function named "mcp.<server>.<tool>" with the
// tool's original name, not the camelCased one: a Read call when the server
// says it is read-only, else Irreversible. DefaultPolicy allows the first and
// asks about the second unless granted; a yes covers the whole tool for the
// session, whatever arguments it is next called with.
//
// serverName becomes part of the require() path and of the policy name,
// so it is limited to letters, digits, '-' and '_': a '.' would make
// "mcp.<server>.*" ambiguous.
func MCPPack(ctx context.Context, serverName string, sess MCPSession, cfg MCPConfig) (sandbox.Pack, error) {
	if !mcpServerRe.MatchString(serverName) {
		return sandbox.Pack{}, fmt.Errorf("ext: MCPPack: server name %q must be non-empty and use only letters, digits, '-' and '_'", serverName)
	}
	if sess == nil {
		return sandbox.Pack{}, fmt.Errorf("ext: MCPPack: nil session for server %q", serverName)
	}
	listed, err := sess.ListTools(ctx)
	if err != nil {
		return sandbox.Pack{}, fmt.Errorf("ext: MCPPack: listing tools of %q: %w", serverName, err)
	}
	if len(listed) == 0 {
		return sandbox.Pack{}, fmt.Errorf("ext: MCPPack: server %q offers no tools", serverName)
	}

	used := map[string]bool{}
	tools := make([]mcpTool, 0, len(listed))
	for _, t := range listed {
		if cfg.IgnoreReadOnlyHint {
			t.ReadOnly = false
		}
		tools = append(tools, mcpTool{MCPTool: t, fn: dedupeName(mcpFuncName(t.Name), used)})
	}

	module := "mcp/" + serverName
	description := cfg.Description
	if description == "" {
		description = fmt.Sprintf("Tools of the %s MCP server (%d)", serverName, len(tools))
	}
	decls := renderMCPModule(module, tools)

	m := &mcpServer{ctx: ctx, name: serverName, sess: sess}

	// One global per server rather than a shared one, so two MCP packs in a
	// sandbox cannot overwrite each other's bridge.
	bridge := "_mcp_" + strings.NewReplacer("-", "_").Replace(serverName)
	funcs := make([]sandbox.FuncSpec, 0, len(tools))
	for _, t := range tools {
		funcs = append(funcs, m.spec(bridge, t))
	}

	return sandbox.Pack{
		Name:        module,
		Description: description,
		Prompt:      mcpPrompt(module, description, tools, decls, cfg.inlineTools()),
		HelpEntries: map[string]string{module: decls},
		Funcs:       funcs,
		Install: func(sb *sandbox.Sandbox) {
			sb.AddSkillCode(module, renderMCPModuleJS(bridge, tools))
		},
	}, nil
}

type mcpTool struct {
	MCPTool
	fn string // the camelCased, deduplicated JS name
}

type mcpServer struct {
	ctx  context.Context
	name string
	sess MCPSession
}

// spec is the gated function behind one tool. It returns {ok, v} rather than
// throwing for isError, so the JS wrapper can throw a real Error — a Go
// error would reach the script as an opaque GoError.
//
// The grant covers the whole tool (an empty key). The question names the
// tool, not the arguments: a question carrying arguments would ask again for
// every distinct call and teach people to approve without reading.
func (m *mcpServer) spec(bridge string, t mcpTool) sandbox.FuncSpec {
	class := sandbox.Irreversible
	if t.ReadOnly {
		class = sandbox.Read
	}
	name := "mcp." + m.name + "." + t.Name
	return sandbox.FuncSpec{
		Name:   name,
		Global: bridge + "." + t.fn,
		Class:  class,
		// A tool's reply is the remote server's data and its effect is the
		// remote server's; the pack cannot know either. Recorded answers
		// (phase 2.2) are how a scenario stands in for the server.
		NoSimulation: "an MCP tool's answer and effect belong to the remote server; the scenario answers it, or a recorded answer does (phase 2.2)",
		// A tool's reply is whatever the remote server (or the data behind
		// it) says, whether or not the tool only reads.
		Untrusted: true,
		Validate: func(c sandbox.Call) error {
			if c.Arg(0) != nil && c.Map(0) == nil {
				return fmt.Errorf("%s: the argument must be one object, e.g. %s({ ... })", t.fn, t.fn)
			}
			return nil
		},
		Ask: func(sandbox.Call) string {
			question := fmt.Sprintf("Allow the agent to call %s on the %q MCP server?", t.Name, m.name)
			if first := firstLine(t.Description); first != "" {
				question += " (" + first + ")"
			}
			return question
		},
		GrantKey: func(sandbox.Call) string { return "" },
		Handler: func(c sandbox.Call) (any, error) {
			args := c.Map(0)
			if args == nil {
				args = map[string]any{}
			}
			res, err := m.sess.CallTool(m.ctx, t.Name, args)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", name, err)
			}
			if res.IsError {
				msg := strings.TrimSpace(res.Text)
				if msg == "" {
					msg = "the tool reported an error and gave no message"
				}
				return map[string]any{"ok": false, "v": msg}, nil
			}
			return map[string]any{"ok": true, "v": mcpValue(res)}, nil
		},
	}
}

// mcpValue picks the value a script sees. See MCPPack for why only
// objects and arrays are parsed out of text.
func mcpValue(res MCPResult) any {
	if res.Structured != nil {
		return res.Structured
	}
	trimmed := strings.TrimSpace(res.Text)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var v any
		if json.Unmarshal([]byte(trimmed), &v) == nil {
			return v
		}
	}
	return res.Text
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
