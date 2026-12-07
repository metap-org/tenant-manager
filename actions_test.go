package tenantmanager

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/action/actiontest"
	"github.com/metap-org/metap/pkg/permission"

	"github.com/metap-org/tenant-manager/entities"
)

type fakeProvisioning struct {
	err   error
	calls []uuid.UUID
}

func (f *fakeProvisioning) Provision(_ context.Context, id uuid.UUID) (string, error) {
	f.calls = append(f.calls, id)
	return "tenant_x", f.err
}

func run(f *fakeProvisioning, state string) (actiontest.Result, uuid.UUID) {
	id := uuid.New()
	res := actiontest.Run(
		Provision(f),
		actiontest.Call(
			entities.Tenants,
			entities.ActionProvision,
			id,
			nil,
			actiontest.Caller(permission.RoleAdmin),
		),
		func(r *actiontest.Records) {
			r.Store(entities.Tenants, id, map[string]any{"name": "acme", "state": state})
		},
	)
	return res, id
}

func TestProvisioningActivatesTheTenant(t *testing.T) {
	f := &fakeProvisioning{}
	res, id := run(f, entities.StateProvisioning)
	require.NoError(t, res.Err)
	assert.Equal(t, []uuid.UUID{id}, f.calls)
	require.Len(t, res.Records.Writes, 1)
	assert.JSONEq(t, `"active"`, string(res.Records.Writes[0].Data[entities.FieldState]))
	assert.JSONEq(t, `"tenant_x"`, string(res.Out["database"]))
}

func TestOnlyAProvisioningTenantCanBeProvisioned(t *testing.T) {
	for _, state := range []string{entities.StateActive, entities.StateSuspended, entities.StateDeleted} {
		f := &fakeProvisioning{}
		res, _ := run(f, state)
		se, ok := action.AsError(res.Err)
		require.True(t, ok, state)
		assert.EqualValues(t, http.StatusConflict, se.Status, state)
		assert.Empty(t, f.calls, "no database is created for a %s tenant", state)
		assert.Empty(t, res.Records.Writes)
	}
}

func TestAFailedProvisionLeavesTheTenantProvisioning(t *testing.T) {
	f := &fakeProvisioning{err: errors.New("no space")}
	res, _ := run(f, entities.StateProvisioning)
	require.Error(t, res.Err)
	assert.Empty(
		t,
		res.Records.Writes,
		"the tenant stays provisioning so the action can be run again",
	)
}
