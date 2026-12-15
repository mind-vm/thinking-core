package mcpserver

import (
	"slices"
	"strings"

	"github.com/mind-vm/thinking-core/workflow"
)

// simulatorRole is the HTTP API's simulator role. The engine's simulation
// methods take no actor, so this package is the only place that checks it.
const simulatorRole = "simulator"

// readRoles are the roles that open the read tier: someone who writes
// workflows, simulates them, or has been trusted with production contents or
// operations may look at what exists.
var readRoles = []string{workflow.AuthorRole, simulatorRole, workflow.MCPContentsRole, workflow.MCPOpsRole}

// guard says who may call a tool: any one of Any, and every one of All. The
// tenant's own token never passes; it does not reach a tool at all.
type guard struct {
	Any []string
	All []string
}

func (g guard) allows(a workflow.Actor) bool {
	if a.Admin || a.Name == "" {
		return false
	}
	if len(g.Any) > 0 && !holdsAny(a, g.Any) {
		return false
	}
	return !slices.ContainsFunc(g.All, func(r string) bool { return !slices.Contains(a.Roles, r) })
}

func (g guard) describe() string {
	var parts []string
	if len(g.Any) > 0 {
		parts = append(parts, roleList(g.Any))
	}
	if len(g.All) > 0 {
		parts = append(parts, "the role(s) "+strings.Join(g.All, ", "))
	}
	return strings.Join(parts, " and ")
}

var (
	readGuard = guard{Any: readRoles}
	// simGuard: reading simulations is the simulator's own business, so the
	// role is required on top of the tier's, as in the HTTP API.
	simGuard = guard{Any: readRoles, All: []string{simulatorRole}}
	// authorGuard opens the author and scenarios tiers. Scenarios shares it:
	// the tiers differ in what they show, not in who may be served them, and
	// the engine's proposer rule keeps the two jobs with two people.
	// contentsGuard and opsGuard each need their own role and nothing else:
	// the read tier's roles do not open production contents or the controls.
	contentsGuard = guard{Any: []string{workflow.MCPContentsRole}}
	opsGuard      = guard{Any: []string{workflow.MCPOpsRole}}
	authorGuard   = guard{Any: []string{workflow.AuthorRole}}
	// authorSimGuard is for what runs a draft's code. AuthorTools checks the
	// simulator role itself for simulate and coverage, but StartSimulation
	// takes an actor and checks no role at all, so this guard is the only
	// check there; it is required here for all three.
	authorSimGuard = guard{Any: []string{workflow.AuthorRole}, All: []string{simulatorRole}}
)

// toolGuards is the authorisation of every tool. A test requires a row for
// each registered tool and none for a tool that does not exist, so a new tool
// cannot ship without saying who may call it.
var toolGuards = map[string]guard{
	"definitions_list":        readGuard,
	"definition_get":          readGuard,
	"diagram":                 readGuard,
	"instances_list":          readGuard,
	"instance_get":            readGuard,
	"instance_counts":         readGuard,
	"flow_state":              readGuard,
	"triggers":                readGuard,
	"simulations_list":        simGuard,
	"simulation_get":          simGuard,
	"simulation_coverage":     simGuard,
	"catalog":                 authorGuard,
	"cases_list":              authorGuard,
	"open_case":               authorGuard,
	"revise_criteria":         authorGuard,
	"add_criteria":            authorGuard,
	"case_info":               authorGuard,
	"check_workflow":          authorGuard,
	"simulate":                authorSimGuard,
	"coverage":                authorSimGuard,
	"propose_workflow":        authorGuard,
	"case_diagram":            authorGuard,
	"diagram_edit":            authorGuard,
	"diagram_edit_propose":    authorGuard,
	"case_withdraw_scenarios": authorGuard,
	"proposal_get":            authorGuard,
	"start_simulation":        authorSimGuard,
	"case_brief":              authorGuard,
	"check_scenario":          authorGuard,
	"submit_scenarios":        authorGuard,
	"instance_detail":         contentsGuard,
	"instance_steps":          contentsGuard,
	"instance_events":         contentsGuard,
	"instance_signals":        contentsGuard,
	"approvals_list":          contentsGuard,
	"start_instance":          opsGuard,
	"signal":                  opsGuard,
	"pause":                   opsGuard,
	"resume":                  opsGuard,
	"kill":                    opsGuard,
}
