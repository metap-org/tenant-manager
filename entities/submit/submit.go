// Package submit registers tenant-manager's entities with metap when it is imported. Only the
// tenant-manager binary does; see package entities.
package submit

import (
	"github.com/metap-org/metap/pkg/metadata"

	"github.com/metap-org/tenant-manager/entities"
)

func init() {
	metadata.SubmitEntity(entities.TenantEntity)
	metadata.SubmitEntity(entities.SupportSessionEntity)
	metadata.SubmitEntity(entities.OwnerRecoveryEntity)
}
