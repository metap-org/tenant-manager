// Package tenantmanager wires tenant-manager's actions into a metap service.
package tenantmanager

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/crud"
	"github.com/metap-org/metap/pkg/kit/errcode"
	"github.com/metap-org/metap/pkg/web"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
)

// Provisioning is what the provision action needs: create a tenant's database and name it.
// *provision.Provisioner is the real one.
type Provisioning interface {
	Provision(ctx context.Context, id uuid.UUID) (string, error)
}

var _ Provisioning = (*provision.Provisioner)(nil)

// RegisterActions registers the actions the tenant entity declares: provision, and (when platform is not
// nil) the platform admin's actions inside a tenant's database. directory finds the caller's address.
func RegisterActions(p Provisioning, platform ...PlatformActions) func(*web.State, *crud.ActionRegistry) error {
	return func(state *web.State, reg *crud.ActionRegistry) error {
		deps := state.ActionDeps()
		deps.Records = state.Crud
		if err := Provision(p).Register(reg, deps); err != nil {
			return err
		}
		for _, pa := range platform {
			if err := pa.Register(reg, deps); err != nil {
				return err
			}
		}
		return nil
	}
}

type tenantRecord struct {
	State string `json:"state"`
}

// ProvisionResult is what the provision action answers.
type ProvisionResult struct {
	Database string `json:"database"`
}

// Provision is the action tm.tenants.provision: it creates the tenant's database, migrates it and
// marks the tenant active. A tenant that is not "provisioning" is refused. A failure leaves the
// tenant provisioning, and the action can be run again.
func Provision(p Provisioning) action.Action {
	return action.Record(entities.Tenants, entities.ActionProvision,
		func(ctx context.Context, a *action.Ctx, rec tenantRecord, _ action.None) (ProvisionResult, error) {
			if rec.State != entities.StateProvisioning {
				return ProvisionResult{}, crud.NewServiceErrorMsg(http.StatusConflict, errcode.InvalidTransition,
					"only a tenant in state provisioning can be provisioned")
			}
			database, err := p.Provision(ctx, a.ID)
			if err != nil {
				return ProvisionResult{}, err
			}
			active, _ := json.Marshal(entities.StateActive)
			if _, err := a.Records.Update(ctx, entities.Tenants, a.ID, a.Current.Version,
				crud.JsonObject{entities.FieldState: active}, a.RC, nil); err != nil {
				return ProvisionResult{}, err
			}
			a.Audit("provision", a.ID, map[string]string{"database": database})
			return ProvisionResult{Database: database}, nil
		})
}
