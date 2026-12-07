package entities

import (
	"github.com/metap-org/metap/pkg/metadata"
	"github.com/metap-org/metap/pkg/reconciler"
)

// The platform's own record of what its admins did inside tenants. The effect itself lives in the
// tenant's database (meta_support_grants, meta_owner_recoveries); these rows let the platform
// list and audit it without opening every tenant database. They are written by actions only.
const (
	SupportSessions = "tm.support_sessions"
	OwnerRecoveries = "tm.owner_recoveries"
)

// Fields of the ledgers.
const (
	FieldTenantRef      = "tenantRef"
	FieldGrantID        = "grantId"
	FieldMemberID       = "memberId"
	FieldStartedBy      = "startedBy"
	FieldRole           = "role"
	FieldExpiresAt      = "expiresAt"
	FieldNewOwnerMember = "newOwnerMember"
	FieldReason         = "reason"
	FieldRequestedBy    = "requestedBy"
	FieldEffectiveAt    = "effectiveAt"
)

// Recovery states.
const (
	RecoveryPending   = "pending"
	RecoveryCompleted = "completed"
	RecoveryCancelled = "cancelled"
)

// SupportSessionEntity is one support session a platform admin opened in a tenant.
func SupportSessionEntity() metadata.EntityDefinition {
	return metadata.EntityDefinition{
		Name:      SupportSessions,
		Label:     "Support session",
		TableName: reconciler.QualifiedTableNameIn(SupportSessions, "tm"),
		Fields: []metadata.EntityField{
			metadata.NewField(FieldTenantRef, "Tenant", metadata.KindID).Require().Index(),
			metadata.NewField(FieldGrantID, "Grant", metadata.KindID).Require(),
			metadata.NewField(FieldMemberID, "Support account", metadata.KindID).Require(),
			metadata.NewField(FieldStartedBy, "Started by", metadata.KindString).Require().Search(),
			metadata.NewField(FieldRole, "Role", metadata.KindString).Require(),
			metadata.NewField(FieldExpiresAt, "Expires at", metadata.KindDatetime).Require().Sort(),
		},
		ListViews: []metadata.EntityListView{{
			Name: "default", Label: "Default",
			Fields:      []string{FieldTenantRef, FieldStartedBy, FieldRole, FieldExpiresAt},
			Filters:     []string{FieldTenantRef},
			DefaultSort: metadata.Ptr(FieldExpiresAt),
			MaxLimit:    100,
		}},
	}
}

// OwnerRecoveryEntity is one request to hand a tenant's ownership to another member.
func OwnerRecoveryEntity() metadata.EntityDefinition {
	return metadata.EntityDefinition{
		Name:      OwnerRecoveries,
		Label:     "Owner recovery",
		TableName: reconciler.QualifiedTableNameIn(OwnerRecoveries, "tm"),
		Fields: []metadata.EntityField{
			metadata.NewField(FieldTenantRef, "Tenant", metadata.KindID).Require().Index(),
			metadata.NewField(FieldNewOwnerMember, "New owner", metadata.KindID).Require(),
			metadata.NewField(FieldReason, "Reason", metadata.KindString).Require(),
			metadata.NewField(FieldRequestedBy, "Requested by", metadata.KindString).
				Require().
				Search(),
			metadata.NewField(FieldEffectiveAt, "Effective at", metadata.KindDatetime).
				Require().
				Sort(),
			metadata.EnumField(FieldState, "State", RecoveryPending, RecoveryCompleted, RecoveryCancelled).
				Require().
				Index(),
		},
		ListViews: []metadata.EntityListView{{
			Name: "default", Label: "Default",
			Fields:      []string{FieldTenantRef, FieldRequestedBy, FieldState, FieldEffectiveAt},
			Filters:     []string{FieldTenantRef, FieldState},
			DefaultSort: metadata.Ptr(FieldEffectiveAt),
			MaxLimit:    100,
		}},
	}
}

func init() {
	metadata.SubmitEntity(SupportSessionEntity)
	metadata.SubmitEntity(OwnerRecoveryEntity)
}
