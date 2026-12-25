// Package entities declares what tenant-manager stores: one record per tenant. metap reads the
// definition to build the table, the REST routes and the permission checks. Importing this package registers
// nothing, so a product can use registry, resolve or lifecycle without getting these tables and routes of its
// own; package entities/submit registers them for tenant-manager itself.
package entities

import (
	"github.com/metap-org/metap/pkg/metadata"
	"github.com/metap-org/metap/pkg/permission"
	"github.com/metap-org/metap/pkg/reconciler"
)

// Tenants is the entity name.
const Tenants = "tm.tenants"

// Field names, declared once.
const (
	FieldName     = "name"
	FieldState    = "state"
	FieldHostname = "hostname"
	// FieldDeletionRequestedAt and FieldDeletionEffectiveAt are set while a deletion is scheduled: the
	// tenant is suspended from the request until the retention runs out, then deleted (lifecycle).
	FieldDeletionRequestedAt = "deletionRequestedAt"
	FieldDeletionEffectiveAt = "deletionEffectiveAt"
	// FieldCell is the cell (package cells) whose server has the tenant's database. Empty is the default one.
	FieldCell = "cell"
	// FieldMovingTo is set while the database moves to that cell. Nobody is served in that time.
	FieldMovingTo = "movingTo"
	// FieldLimits is what this tenant may use when that differs from what the product gives everybody, as an
	// object of whole numbers (registry.SetLimits).
	FieldLimits = "limits"
	// FieldSleep says where the database is when nobody used it for long: "" is on its server, and the others are
	// SleepClosing, SleepAsleep and SleepWaking.
	FieldSleep = "sleep"
	// FieldUsedAt is a time at which somebody used the tenant. It is only looked up when it is long ago.
	FieldUsedAt = "usedAt"
)

// RolePlatformAdmin is the role of the people who run the platform. They are accounts of tenant-manager's
// own database (the platform tenant, uuid.Nil); a tenant's admin is never one.
const RolePlatformAdmin = "platform_admin"

// Actions of a tenant. provision is for the tenant's own admin of the platform; the rest act inside the
// tenant's database on behalf of a platform admin.
const (
	// ActionProvision creates the tenant's database and makes the tenant active.
	ActionProvision = "provision"
	// ActionStartSupportSession opens a support session under the tenant admin's active grant.
	ActionStartSupportSession = "startSupportSession"
	// ActionRequestOwnerRecovery, ActionCompleteOwnerRecovery and ActionCancelOwnerRecovery hand a
	// tenant's ownership to someone else after a waiting period.
	ActionRequestOwnerRecovery  = "requestOwnerRecovery"
	ActionCompleteOwnerRecovery = "completeOwnerRecovery"
	ActionCancelOwnerRecovery   = "cancelOwnerRecovery"
	// ActionCancelDeletion reopens a tenant whose owner asked to delete it, while it still waits.
	ActionCancelDeletion = "cancelDeletion"
)

// The states of a tenant. A tenant's database is always named from its id (see provision.DatabaseName), so
// nothing stored here can point a tenant at another tenant's database: FieldCell only says on which server.
const (
	StateProvisioning = "provisioning"
	StateActive       = "active"
	StateSuspended    = "suspended"
	StateDeleted      = "deleted"
)

// Where a database is that nobody needs (cells.Sleep).
const (
	// SleepClosing is on its way to the storage. Its server still has it.
	SleepClosing = "closing"
	// SleepAsleep is in the storage only.
	SleepAsleep = "asleep"
	// SleepWaking is on its way back. The storage still has it.
	SleepWaking = "waking"
)

// TableName is the table the registry reads.
var TableName = reconciler.QualifiedTableNameIn(Tenants, "tm")

// TenantEntity is one tenant: a name and where it stands. Its id is the tenant id every other
// product sees in a token.
func TenantEntity() metadata.EntityDefinition {
	name := metadata.NewField(FieldName, "Name", metadata.KindString).Require().Sort().Search()
	name.Unique = metadata.Ptr(true)
	hostname := metadata.NewField(FieldHostname, "Hostname", metadata.KindString).Index().Search()
	hostname.Unique = metadata.Ptr(true)
	requested := metadata.NewField(
		FieldDeletionRequestedAt,
		"Deletion requested at",
		metadata.KindDatetime,
	)
	requested.System = metadata.Ptr(true)
	effective := metadata.NewField(
		FieldDeletionEffectiveAt,
		"Deletion effective at",
		metadata.KindDatetime,
	)
	effective.System = metadata.Ptr(true)
	cell := metadata.NewField(FieldCell, "Cell", metadata.KindString).Index()
	cell.System = metadata.Ptr(true)
	movingTo := metadata.NewField(FieldMovingTo, "Moving to cell", metadata.KindString)
	movingTo.System = metadata.Ptr(true)
	limits := metadata.NewField(FieldLimits, "Limits", metadata.KindJSON)
	limits.System = metadata.Ptr(true)
	sleep := metadata.NewField(FieldSleep, "Sleep", metadata.KindString)
	sleep.System = metadata.Ptr(true)
	usedAt := metadata.NewField(FieldUsedAt, "Used at", metadata.KindDatetime)
	usedAt.System = metadata.Ptr(true)
	return metadata.EntityDefinition{
		Name:      Tenants,
		Label:     "Tenant",
		TableName: TableName,
		Fields: []metadata.EntityField{
			name,
			hostname,
			metadata.EnumField(FieldState, "State", StateProvisioning, StateActive, StateSuspended, StateDeleted).
				Require().
				Index(),
			requested,
			effective,
			cell,
			movingTo,
			limits,
			sleep,
			usedAt,
		},
		ListViews: []metadata.EntityListView{{
			Name: "default", Label: "Default",
			Fields:      []string{FieldName, FieldHostname, FieldState, FieldCell},
			Filters:     []string{FieldState, FieldCell},
			DefaultSort: metadata.Ptr(FieldName),
			MaxLimit:    100,
		}},
		Audit: &metadata.EntityAuditConfig{Enabled: true},
		Actions: []metadata.EntityAction{
			{
				Name:        ActionProvision,
				Label:       "Provision",
				Description: "Create the tenant's database and activate the tenant.",
				Scope:       metadata.ActionScopeRecord,
				Roles:       []string{permission.RoleAdmin},
			},
			platformAction(
				ActionStartSupportSession,
				"Start support session",
				"Open a support session in the tenant under its admin's active support grant.",
			),
			platformAction(
				ActionRequestOwnerRecovery,
				"Request owner recovery",
				"Ask to hand the tenant's ownership to another member; it completes after a waiting period.",
			),
			platformAction(
				ActionCompleteOwnerRecovery,
				"Complete owner recovery",
				"Hand the ownership over once the waiting period has passed.",
			),
			platformAction(
				ActionCancelOwnerRecovery,
				"Cancel owner recovery",
				"Cancel the pending recovery.",
			),
			platformAction(
				ActionCancelDeletion,
				"Cancel deletion",
				"Reopen a tenant whose owner asked to delete it, for an owner who lost the emailed link.",
			),
		},
	}
}

func platformAction(name, label, description string) metadata.EntityAction {
	return metadata.EntityAction{
		Name:        name,
		Label:       label,
		Description: description,
		Scope:       metadata.ActionScopeRecord,
		Roles:       []string{RolePlatformAdmin},
	}
}
