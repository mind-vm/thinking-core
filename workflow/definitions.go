package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// maxWorkflowCodeBytes bounds a workflow's script. It is stored with every
// version and read by every phase of every instance.
const maxWorkflowCodeBytes = 256 << 10

// ParseAgentRefs reads the names a workflow declares as `name` or `name@3`
// into a map of name to version, where 0 means "the latest at publish".
func ParseAgentRefs(refs []string) (map[string]int, error) {
	out := make(map[string]int, len(refs))
	for _, r := range refs {
		name, ver, pinned := strings.Cut(r, "@")
		if name == "" {
			return nil, fmt.Errorf("agents: %q has no name", r)
		}
		v := 0
		if pinned {
			n, err := strconv.Atoi(ver)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("agents: %q: the version after @ must be a positive number", r)
			}
			v = n
		}
		if prev, dup := out[name]; dup && prev != v {
			return nil, fmt.Errorf("agents: %q is declared twice with different versions", name)
		}
		out[name] = v
	}
	return out, nil
}

// checkAuthoringPacks refuses the one combination no agent may hold: the pen
// and the scenarios in one definition. A scenario writer must not see code
// (ADR-0034), and both packs bind catalog(), which a sandbox cannot bind twice.
func checkAuthoringPacks(d Definition) error {
	if slices.Contains(d.Packs, PackAuthor) && slices.Contains(d.Packs, PackAuthorScenarios) {
		return fmt.Errorf("a definition cannot hold both %q and %q: a scenario writer must not see code, and the assistant that writes it must not judge it", PackAuthor, PackAuthorScenarios)
	}
	return nil
}

// checkProposable is checkWorkflowIn for a draft somebody proposes. A proposal
// is judged by the branches of its diagram and by wrong copies of its code, and
// both are made from JavaScript only.
func checkProposable(d Definition) error {
	if !inJavaScript(d) {
		return fmt.Errorf("a workflow in %q cannot be proposed so far: the check needs its diagram and counter-tests; simulate it and publish the definition", d.Language)
	}
	return checkWorkflowIn(javaScript{}, d)
}

// checkWorkflowIn is everything about a workflow that can be decided without
// the database.
func checkWorkflowIn(lang Language, d Definition) error {
	switch {
	case strings.TrimSpace(d.Code) == "":
		return errors.New("a workflow needs code")
	case len(d.Code) > maxWorkflowCodeBytes:
		return fmt.Errorf("the code is %d bytes, over the %d a workflow may have", len(d.Code), maxWorkflowCodeBytes)
	case slices.Contains(d.Packs, "ai"):
		return errors.New(`a workflow cannot use the "ai" pack: judgment belongs in an agent, called with agent()`)
	case slices.Contains(d.Packs, PackAuthor) || slices.Contains(d.Packs, PackAuthorScenarios):
		// A workflow's script is its author's; the assistant that writes
		// workflows is an agent, and a workflow holding its pen would
		// publish code nobody proposed.
		return errors.New(`a workflow cannot use an authoring pack ("author", "author.scenarios"): they are for agents`)
	}
	names := make(map[string]bool, len(d.Agents))
	for n := range d.Agents {
		names[n] = true
	}
	return lang.Check(d.Code, names)
}

// pinAgents resolves each declared agent to a version of an agent-kind
// definition of the tenant. A workflow cannot name another workflow: a child
// that waits for its own children is a design of its own, and the check keeps
// a cycle from being written.
func pinAgents(ctx context.Context, q pgstore.Querier, tenantID string, want map[string]int) (map[string]int, error) {
	pins := make(map[string]int, len(want))
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		var version int
		var kind string
		err := q.QueryRow(ctx,
			`SELECT version, kind FROM definitions WHERE tenant_id = $1 AND id = $2 AND ($3 = 0 OR version = $3)
			 ORDER BY version DESC LIMIT 1`, tenantID, name, want[name]).Scan(&version, &kind)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if want[name] > 0 {
				return nil, fmt.Errorf("agents: %s@%d is not a definition of this tenant; publish it first", name, want[name])
			}
			return nil, fmt.Errorf("agents: %q is not a definition of this tenant; publish it first", name)
		case err != nil:
			return nil, fmt.Errorf("workflow: resolve agent %s: %w", name, err)
		case kind != KindAgent:
			return nil, fmt.Errorf("agents: %q is a %s; a workflow can call only agents", name, kind)
		}
		pins[name] = version
	}
	return pins, nil
}

// maxInputBytes bounds what an instance may be started with: it is stored as
// the run's first message and as state.input, and read by every phase.
const maxInputBytes = 256 << 10

// startMessage is the first message of a new instance and the state laid
// under its first run.
//
// A workflow's message is its input as canonical JSON (compact, keys sorted),
// which makes it the run's user step: what the instance was started with
// counts as text a person wrote, which the taint check relies on when an
// effect's target came from the input and nowhere else.
func startMessage(def Definition, spec StartSpec) (message string, state any, err error) {
	hasInput := len(spec.Input) > 0
	if spec.Foreign {
		return foreignStart(spec, hasInput)
	}
	if def.Kind != KindWorkflow {
		switch {
		case hasInput && spec.Message != "":
			return "", nil, invalidf("give an agent a Message or an Input, not both")
		case hasInput:
			msg, err := inputAsMessage(spec.Input)
			if err != nil {
				return "", nil, err
			}
			if msg == "" {
				return "", nil, invalidf("an agent needs a first message")
			}
			spec.Message = msg
		case spec.Message == "":
			return "", nil, invalidf("an agent needs a first message")
		}
		if len(spec.InitialState) > 0 {
			state = string(spec.InitialState)
		}
		return spec.Message, state, nil
	}
	switch {
	case spec.Message != "":
		return "", nil, invalidf("%s is a workflow, which is started with an Input, not a Message", def.ID)
	case !hasInput:
		return "", nil, invalidf("%s is a workflow and needs an Input (any JSON, null if it takes none)", def.ID)
	case len(spec.InitialState) > 0:
		return "", nil, invalidf("a workflow takes its input as Input; InitialState would be overwritten by it")
	case len(spec.Input) > maxInputBytes:
		return "", nil, invalidf("the input is %d bytes, over the %d a workflow can start with", len(spec.Input), maxInputBytes)
	}
	canon, err := canonicalJSON(spec.Input)
	if err != nil {
		return "", nil, invalidf("the input must be JSON: %v", err)
	}
	st, err := json.Marshal(map[string]json.RawMessage{"input": canon})
	if err != nil {
		return "", nil, err
	}
	return string(canon), string(st), nil
}

// foreignStartBody is the first message of an instance a third party started.
// It is a constant on purpose: the first message counts as text a person
// wrote, and whatever the sender put in the body must not.
const foreignStartBody = "(started by webhook)"

// foreignStartBodyMCP is the same for an instance an MCP client started: the
// first step should not tell the model a third party's webhook woke it when a
// model's tool call did. Still a constant, never the data.
const foreignStartBodyMCP = "(started over MCP)"

// foreignStart is startMessage for StartSpec.Foreign, the same for agents and
// workflows: the input is state.input for the script to read, never a message.
func foreignStart(spec StartSpec, hasInput bool) (string, any, error) {
	switch {
	case spec.Message != "":
		return "", nil, invalidf("a foreign start takes its data as Input, not a Message")
	case len(spec.InitialState) > 0:
		return "", nil, invalidf("a foreign start takes its data as Input; InitialState would be overwritten by it")
	case !hasInput:
		return "", nil, invalidf("a foreign start needs an Input (any JSON, null if there is none)")
	case len(spec.Input) > maxInputBytes:
		return "", nil, invalidf("the input is %d bytes, over the %d an instance can start with", len(spec.Input), maxInputBytes)
	}
	canon, err := canonicalJSON(spec.Input)
	if err != nil {
		return "", nil, invalidf("the input must be JSON: %v", err)
	}
	st, err := json.Marshal(map[string]json.RawMessage{"input": canon})
	if err != nil {
		return "", nil, err
	}
	body := foreignStartBody
	if spec.Origin == OriginMCP {
		body = foreignStartBodyMCP
	}
	return body, string(st), nil
}

// canonicalJSON re-encodes a JSON value with no insignificant whitespace and
// object keys sorted, keeping numbers as written.
func canonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	return json.Marshal(v)
}

// inputAsMessage renders an Input for an agent: a string as it is, anything
// else as indented JSON, so a model reads structure the way a person would.
func inputAsMessage(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return "", invalidf("the input must be JSON: %v", err)
	}
	return buf.String(), nil
}

// GetDefinition returns one version of the tenant's definition, the latest for
// version 0. It is how a client reads what a version says (its code, its hash,
// the agents it pins) without having kept the file it was published from.
func (e *Engine) GetDefinition(ctx context.Context, tenantID, id string, version int) (Definition, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return Definition{}, err
	}
	return loadDefinition(ctx, e.pool, tenantID, id, version)
}

// CheckDefinition runs the checks PutDefinition runs on a workflow that need
// no database: the code against the static rules and the sandbox's own check.
// It cannot know whether the agents it names exist, which only a publish can
// tell. An agent definition has its output schema to check, if it has one.
//
// It knows JavaScript only; see CheckDefinitionWith.
func CheckDefinition(d Definition) error { return CheckDefinitionWith(Options{}, d) }

// CheckDefinitionWith is CheckDefinition with the languages of o.
func CheckDefinitionWith(o Options, d Definition) error {
	if d.Kind != KindWorkflow {
		if d.hasOutputSchema() {
			return CheckOutputSchema(d.OutputSchema)
		}
		return nil
	}
	lang, err := languageOf(&o, d)
	if err != nil {
		return err
	}
	return checkWorkflowIn(lang, d)
}

// DefinitionSummary is one definition id as a list shows it: no code, no
// schema, nothing that needs the definition's body to be read.
type DefinitionSummary struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Latest is the highest version; Versions are all of them, ascending.
	Latest   int   `json:"latest"`
	Versions []int `json:"versions"`
	// Retired and WatchOpen describe the latest version.
	Retired   bool `json:"retired"`
	WatchOpen bool `json:"watch_open"`
}

// maxDefinitions bounds the list, like the other list reads; a tenant past it
// reads the rest by id.
const maxDefinitions = 1000

// Definitions lists the tenant's definitions by id, with the versions each
// has. It reads no code, so a caller allowed to list may still not be one who
// may read a definition.
func (e *Engine) Definitions(ctx context.Context, tenantID string) ([]DefinitionSummary, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id, kind, version, retired_at IS NOT NULL, watch_ended_at IS NULL
		 FROM definitions WHERE tenant_id = $1 ORDER BY id, version`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("workflow: list definitions: %w", err)
	}
	defer rows.Close()
	out := []DefinitionSummary{}
	for rows.Next() {
		var id, kind string
		var version int
		var retired, watch bool
		if err := rows.Scan(&id, &kind, &version, &retired, &watch); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != id {
			if n == maxDefinitions {
				break
			}
			out = append(out, DefinitionSummary{ID: id, Kind: kind, Versions: []int{}})
		}
		d := &out[len(out)-1]
		d.Versions = append(d.Versions, version)
		d.Latest, d.Retired, d.WatchOpen = version, retired, watch
	}
	return out, rows.Err()
}
