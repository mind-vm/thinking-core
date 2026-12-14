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
)

// toolGuards is the authorisation of every tool. A test requires a row for
// each registered tool and none for a tool that does not exist, so a new tool
// cannot ship without saying who may call it.
var toolGuards = map[string]guard{
	"definitions_list":    readGuard,
	"definition_get":      readGuard,
	"diagram":             readGuard,
	"instances_list":      readGuard,
	"instance_get":        readGuard,
	"instance_counts":     readGuard,
	"flow_state":          readGuard,
	"triggers":            readGuard,
	"simulations_list":    simGuard,
	"simulation_get":      simGuard,
	"simulation_coverage": simGuard,
}
