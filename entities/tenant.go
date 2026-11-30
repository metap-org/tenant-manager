// Package entities declares what tenant-manager stores: one record per tenant. metap reads the
// definition to build the table, the REST routes and the permission checks.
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
	FieldName  = "name"
	FieldState = "state"
)

// ActionProvision creates the tenant's database and makes the tenant active.
const ActionProvision = "provision"

// The states of a tenant. A tenant's database is always named from its id (see provision.DatabaseName), so
// nothing stored here can point a tenant at another tenant's database.
const (
	StateProvisioning = "provisioning"
	StateActive       = "active"
	StateSuspended    = "suspended"
	StateDeleted      = "deleted"
)

// TableName is the table the registry reads.
var TableName = reconciler.QualifiedTableNameIn(Tenants, "tm")

// TenantEntity is one tenant: a name and where it stands. Its id is the tenant id every other
// product sees in a token.
func TenantEntity() metadata.EntityDefinition {
	name := metadata.NewField(FieldName, "Name", metadata.KindString).Require().Sort().Search()
	name.Unique = metadata.Ptr(true)
	return metadata.EntityDefinition{
		Name:      Tenants,
		Label:     "Tenant",
		TableName: TableName,
		Fields: []metadata.EntityField{
			name,
			metadata.EnumField(FieldState, "State", StateProvisioning, StateActive, StateSuspended, StateDeleted).Require().Index(),
		},
		ListViews: []metadata.EntityListView{{
			Name: "default", Label: "Default",
			Fields:      []string{FieldName, FieldState},
			Filters:     []string{FieldState},
			DefaultSort: metadata.Ptr(FieldName),
			MaxLimit:    100,
		}},
		Audit: &metadata.EntityAuditConfig{Enabled: true},
		Actions: []metadata.EntityAction{
			{Name: ActionProvision, Label: "Provision", Description: "Create the tenant's database and activate the tenant.", Scope: metadata.ActionScopeRecord, Roles: []string{permission.RoleAdmin}},
		},
	}
}

func init() { metadata.SubmitEntity(TenantEntity) }
