// Package access is the one place that says what each project role may do.
// The dashboard and the APIs ask Can, so their rules can't drift apart.
package access

import "slices"

// Role is a user's role in one project.
type Role string

const (
	Owner  Role = "owner"  // everything, including members, API keys and the audit log
	Editor Role = "editor" // a viewer, plus retrying deliveries and requesting exports
	Viewer Role = "viewer" // read only
)

// Roles lists the roles from most to least powerful.
var Roles = []Role{Owner, Editor, Viewer}

// Valid reports whether r is a known role.
func (r Role) Valid() bool { return r == Owner || r == Editor || r == Viewer }

// Action is something a member may or may not do in a project.
type Action string

const (
	ViewProject    Action = "view_project"    // events, timelines, deliveries, connections (no secrets), health, reports, exports
	RetryDelivery  Action = "retry_delivery"  // retry a dead delivery
	RequestExport  Action = "request_export"  // request a new export
	ManageMembers  Action = "manage_members"  // invite, change roles, remove members
	ManageAPIKeys  Action = "manage_api_keys" // create and revoke API keys
	ViewAuditLog   Action = "view_audit_log"  // the project's activity log
	ManageSettings Action = "manage_settings" // reserved: project settings stay admin-only for now
)

// Actions lists every action, for tests and documentation.
var Actions = []Action{ViewProject, RetryDelivery, RequestExport, ManageMembers, ManageAPIKeys, ViewAuditLog, ManageSettings}

// table is the permission table. A role not listed for an action may not do it.
var table = map[Action][]Role{
	ViewProject:   {Owner, Editor, Viewer},
	RetryDelivery: {Owner, Editor},
	RequestExport: {Owner, Editor},
	ManageMembers: {Owner},
	ManageAPIKeys: {Owner},
	ViewAuditLog:  {Owner},
	// ManageSettings: nobody; retention and email settings are changed by admins.
}

// Can reports whether a member with this role may take the action.
func Can(r Role, a Action) bool { return slices.Contains(table[a], r) }
