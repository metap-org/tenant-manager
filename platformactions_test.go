package tenantmanager

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/action/actiontest"
	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/platform"
)

type fakeOps struct {
	grantErr error
	started  []uuid.UUID
	recovery *identity.OwnerRecovery
}

func (f *fakeOps) StartSupportSession(
	_ context.Context,
	tenant, _ uuid.UUID,
	_ string,
) (*platform.SupportSession, error) {
	if f.grantErr != nil {
		return nil, f.grantErr
	}
	f.started = append(f.started, tenant)
	return &platform.SupportSession{
		GrantID:   uuid.New(),
		MemberID:  uuid.New(),
		Role:      "analyst",
		Token:     "mk_x",
		ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

func (f *fakeOps) RequestOwnerRecovery(
	_ context.Context,
	_, newOwner, _ uuid.UUID,
	_, _ string,
) (*identity.OwnerRecovery, []string, error) {
	f.recovery = &identity.OwnerRecovery{
		NewOwnerMember: newOwner,
		EffectiveAt:    time.Now().Add(72 * time.Hour),
	}
	return f.recovery, []string{"admin@acme.io"}, nil
}

func (f *fakeOps) CompleteOwnerRecovery(
	context.Context,
	uuid.UUID,
) (*identity.OwnerRecovery, error) {
	return nil, identity.ErrRecoveryNotReady
}

func (f *fakeOps) CancelOwnerRecovery(
	context.Context,
	uuid.UUID,
	uuid.UUID,
) (*identity.OwnerRecovery, error) {
	return &identity.OwnerRecovery{EffectiveAt: time.Now()}, nil
}

func platformActions(f *fakeOps) PlatformActions {
	return PlatformActions{
		Ops:       f,
		Directory: func(context.Context, *action.Unit) (string, error) { return "root@platform.io", nil },
	}
}

func runPlatform(
	a action.Action,
	name string,
	state string,
	input map[string]any,
	seed func(*actiontest.Records),
) (actiontest.Result, uuid.UUID) {
	id := uuid.New()
	res := actiontest.Run(
		a,
		actiontest.Call(
			entities.Tenants,
			name,
			id,
			input,
			actiontest.Caller(entities.RolePlatformAdmin),
		),
		func(r *actiontest.Records) {
			r.Store(entities.Tenants, id, map[string]any{"name": "acme", "state": state})
			if seed != nil {
				seed(r)
			}
		},
	)
	return res, id
}

func TestSupportSessionIsRecordedInTheLedgerAndAnswersTheKeyOnce(t *testing.T) {
	f := &fakeOps{}
	res, id := runPlatform(
		platformActions(f).StartSupportSession(),
		entities.ActionStartSupportSession,
		entities.StateActive,
		nil,
		nil,
	)
	require.NoError(t, res.Err)
	assert.Equal(t, []uuid.UUID{id}, f.started)
	assert.Contains(t, string(res.Out["token"]), "mk_x")
	require.Len(t, res.Records.Writes, 1)
	assert.Equal(t, entities.SupportSessions, res.Records.Writes[0].Entity)
}

func TestPlatformActionsRefuseATenantThatIsNotActive(t *testing.T) {
	for _, state := range []string{entities.StateProvisioning, entities.StateSuspended, entities.StateDeleted} {
		f := &fakeOps{}
		res, _ := runPlatform(
			platformActions(f).StartSupportSession(),
			entities.ActionStartSupportSession,
			state,
			nil,
			nil,
		)
		se, ok := action.AsError(res.Err)
		require.True(t, ok, state)
		assert.Equal(t, uint16(409), se.Status)
		assert.Empty(t, f.started)
	}
}

func TestAMissingGrantIsAConflictNotAnInternalError(t *testing.T) {
	res, _ := runPlatform(
		platformActions(&fakeOps{grantErr: identity.ErrSupportGrantInactive}).StartSupportSession(),
		entities.ActionStartSupportSession,
		entities.StateActive,
		nil,
		nil,
	)
	se, ok := action.AsError(res.Err)
	require.True(t, ok)
	assert.Equal(t, uint16(409), se.Status)
}

func TestOwnerRecoveryRequestNeedsAMemberId(t *testing.T) {
	a := platformActions(&fakeOps{}).RequestOwnerRecovery()
	res, _ := runPlatform(
		a,
		entities.ActionRequestOwnerRecovery,
		entities.StateActive,
		map[string]any{"newOwnerMember": "nope", "reason": "x"},
		nil,
	)
	se, ok := action.AsError(res.Err)
	require.True(t, ok)
	assert.Equal(t, uint16(400), se.Status)

	f := &fakeOps{}
	res, _ = runPlatform(
		platformActions(f).RequestOwnerRecovery(),
		entities.ActionRequestOwnerRecovery,
		entities.StateActive,
		map[string]any{"newOwnerMember": uuid.NewString(), "reason": "owner left"},
		nil,
	)
	require.NoError(t, res.Err)
	assert.Equal(t, entities.RecoveryPending, trimQuotes(string(res.Out["state"])))
	require.Len(t, res.Records.Writes, 1)
	assert.Equal(t, entities.OwnerRecoveries, res.Records.Writes[0].Entity)
}

func TestACompletionThatIsNotReadyIsRefused(t *testing.T) {
	res, _ := runPlatform(
		platformActions(&fakeOps{}).CompleteOwnerRecovery(),
		entities.ActionCompleteOwnerRecovery,
		entities.StateActive,
		nil,
		nil,
	)
	assert.True(
		t,
		errors.Is(res.Err, identity.ErrRecoveryNotReady) ||
			func() bool { se, ok := action.AsError(res.Err); return ok && se.Status == 409 }(),
	)
}

func trimQuotes(s string) string {
	if len(s) >= 2 && s[0] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func TestADeletionThatWaitsCanBeCancelled(t *testing.T) {
	lifecycle := tenancy.NewMemoryLifecycle()
	actions := platformActions(&fakeOps{})
	actions.Lifecycle = lifecycle
	id := uuid.New()
	run := func() actiontest.Result {
		return actiontest.Run(
			actions.CancelDeletion(),
			actiontest.Call(entities.Tenants, entities.ActionCancelDeletion, id, nil,
				actiontest.Caller(entities.RolePlatformAdmin)),
			func(r *actiontest.Records) {
				r.Store(entities.Tenants, id, map[string]any{
					"name": "acme", "state": entities.StateSuspended,
				})
			},
		)
	}
	se, ok := action.AsError(run().Err)
	require.True(t, ok)
	assert.EqualValues(t, http.StatusConflict, se.Status, "nobody asked to delete it")

	require.NoError(t, lifecycle.RequestDeletion(context.Background(), id, time.Now(), time.Hour))
	require.NoError(t, run().Err)
	_, waits := lifecycle.DeletionAt(id)
	assert.False(t, waits)
}
