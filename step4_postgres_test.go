//go:build integration

package tenantmanager_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/permission"
	"github.com/metap-org/metap/pkg/permission/rolestore"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/platform"
	"github.com/metap-org/tenant-manager/resolve"
	"github.com/metap-org/tenant-manager/signup"
)

func (w *world) signups() *signup.Service {
	return &signup.Service{
		Pool:        w.pool,
		Provisioner: w.provisioner,
		TenantPool:  w.router.PoolFor,
	}
}

func (w *world) registerViaSignup(t *testing.T, email, password, name string) *signup.Registered {
	t.Helper()
	ctx := context.Background()
	token, err := signup.Create(ctx, w.pool, signup.Registration{
		Email:       email,
		Password:    password,
		TenantName:  name,
		DisplayName: "Ann",
	}, "", time.Now())
	require.NoError(t, err)
	out, err := w.signups().Verify(ctx, token)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), out.TenantID) })
	return out
}

func TestSignupBuildsATenantItsDatabaseAndItsFirstAdmin(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	out := w.registerViaSignup(t, "ann@acme.io", "a-long-password", "Acme")

	var state string
	require.NoError(
		t,
		w.pool.QueryRow(ctx, fmt.Sprintf(`SELECT state FROM %s WHERE id = $1`, entities.TableName), out.TenantID).
			Scan(&state),
	)
	assert.Equal(t, entities.StateActive, state)

	// The account lives in the tenant's own database, not in tenant-manager's.
	pool, err := w.router.PoolFor(ctx, out.TenantID)
	require.NoError(t, err)
	ident, err := identity.Authenticate(
		ctx,
		pool,
		"ann@acme.io",
		"a-long-password",
		&out.TenantID,
		time.Now(),
	)
	require.NoError(t, err)
	assert.Equal(t, out.MemberID, ident.ID)
	roles, err := rolestore.GetRolesForUser(ctx, pool, out.TenantID, out.MemberID)
	require.NoError(t, err)
	assert.Contains(t, roles, permission.RoleAdmin)
	owner, err := identity.OwnerID(ctx, pool, out.TenantID)
	require.NoError(t, err)
	assert.Equal(t, out.MemberID, owner)
	var n int
	require.NoError(
		t,
		w.pool.QueryRow(ctx, `SELECT count(*) FROM meta_users WHERE lower(email) = 'ann@acme.io'`).
			Scan(&n),
	)
	assert.Zero(t, n, "nothing of the person is in tenant-manager's database")
}

func TestTwoSignupsAreTwoIndependentDatabases(t *testing.T) {
	w := newWorld(t)
	a := w.registerViaSignup(t, "ann@x.io", "a-long-password", "Alpha")
	b := w.registerViaSignup(t, "ann@x.io", "another-password", "Beta")
	assert.NotEqual(t, a.TenantID, b.TenantID)
	assert.Equal(t, provisionName(a.TenantID), currentDatabase(t, w, a.TenantID))
	assert.Equal(t, provisionName(b.TenantID), currentDatabase(t, w, b.TenantID))
}

func TestASignupWithATakenNameKeepsItsLink(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.registerViaSignup(t, "ann@acme.io", "a-long-password", "Acme")
	token, err := signup.Create(
		ctx,
		w.pool,
		signup.Registration{
			Email:      "bob@acme.io",
			Password:   "a-long-password",
			TenantName: "Acme",
		},
		"",
		time.Now(),
	)
	require.NoError(t, err)
	_, err = w.signups().Verify(ctx, token)
	assert.ErrorIs(t, err, signup.ErrNameTaken)
	// The link was put back: after the clash is gone it still works.
	_, err = w.pool.Exec(
		ctx,
		fmt.Sprintf(`UPDATE %s SET name = 'Acme old' WHERE name = 'Acme'`, entities.TableName),
	)
	require.NoError(t, err)
	out, err := w.signups().Verify(ctx, token)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), out.TenantID) })
}

func TestAWorkspaceAnswersOnTheAddressOfItsSignup(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	svc := w.signups()
	svc.BaseDomain = "app.example.com"
	reg := signup.Registration{
		Email:      "ann@acme.io",
		Password:   "a-long-password",
		TenantName: "Acme",
		Address:    "Acme",
	}
	require.NoError(t, svc.Request(ctx, reg))
	pending := func(name string) string {
		var host string
		require.NoError(t, w.pool.QueryRow(ctx,
			`SELECT hostname FROM tm.tm_signups WHERE tenant_name = $1`, name).Scan(&host))
		return host
	}
	host := pending("Acme")
	assert.Equal(t, "acme.app.example.com", host)

	first, err := signup.Create(ctx, w.pool, reg, host, time.Now())
	require.NoError(t, err)
	reg.TenantName = "Acme too"
	second, err := signup.Create(ctx, w.pool, reg, host, time.Now())
	require.NoError(t, err)

	out, err := svc.Verify(ctx, first)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), out.TenantID) })
	assert.Equal(t, host, out.Hostname)
	got, err := resolve.New(w.pool).Resolve(ctx, "ACME.app.example.com:8080", "")
	require.NoError(t, err)
	assert.Equal(t, out.TenantID, got)

	// The address is refused when it is asked for, and when two people had asked before either confirmed.
	require.ErrorIs(t, svc.Request(ctx, reg), signup.ErrAddressTaken)
	_, err = svc.Verify(ctx, second)
	require.ErrorIs(t, err, signup.ErrAddressTaken)

	reg.Address = "www"
	require.ErrorIs(t, svc.Request(ctx, reg), signup.ErrInvalidAddress)
}

func TestTheResolverFindsAnActiveTenantByHostOrHeaderAndRefusesTheRest(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	active := w.addTenant(t, entities.StateActive)
	suspended := w.addTenant(t, entities.StateSuspended)
	for id, host := range map[uuid.UUID]string{active: "acme.example.com", suspended: "gone.example.com"} {
		_, err := w.pool.Exec(
			ctx,
			fmt.Sprintf(`UPDATE %s SET hostname = $2 WHERE id = $1`, entities.TableName),
			id,
			host,
		)
		require.NoError(t, err)
	}
	r := resolve.New(w.pool)

	id, err := r.Resolve(ctx, "ACME.example.com:8443", "")
	require.NoError(t, err)
	assert.Equal(t, active, id)
	id, err = r.Resolve(ctx, "other.host", active.String())
	require.NoError(t, err, "the header wins over the host")
	assert.Equal(t, active, id)

	for _, c := range []struct{ host, header string }{
		{"gone.example.com", ""}, {"nobody.example.com", ""}, {"", suspended.String()},
		{"", uuid.NewString()}, {"", "not-a-uuid"}, {"[::1]:80", ""}, {"", ""},
	} {
		_, err := r.Resolve(ctx, c.host, c.header)
		assert.ErrorIs(t, err, resolve.ErrUnknown, "%+v", c)
	}
}

// tenantWithGrant registers a tenant and has its admin give support a grant.
func tenantWithGrant(t *testing.T, w *world) (*signup.Registered, *platform.Service, *time.Time) {
	t.Helper()
	ctx := context.Background()
	out := w.registerViaSignup(t, "ann@acme.io", "a-long-password", "Acme")
	pool, err := w.router.PoolFor(ctx, out.TenantID)
	require.NoError(t, err)
	_, err = identity.CreateSupportGrant(
		ctx,
		pool,
		identity.NewSupportGrant{
			TenantID:  out.TenantID,
			GrantedBy: out.MemberID,
			Reason:    "debugging",
			Role:      permission.RoleAdmin,
			Hours:     24,
		},
		time.Now(),
	)
	require.NoError(t, err)
	clock := time.Now()
	return out, &platform.Service{
		Pool: w.router.PoolFor,
		Now:  func() time.Time { return clock },
	}, &clock
}

func TestSupportSessionNeedsTheTenantAdminsGrantAndWorksOnlyInThatTenant(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	out, svc, _ := tenantWithGrant(t, w)
	other := w.registerViaSignup(t, "bob@beta.io", "a-long-password", "Beta")

	s, err := svc.StartSupportSession(ctx, out.TenantID, uuid.New(), "root@platform.io")
	require.NoError(t, err)
	assert.Equal(t, permission.RoleAdmin, s.Role)
	assert.WithinDuration(
		t,
		time.Now().Add(8*time.Hour),
		s.ExpiresAt,
		time.Minute,
		"capped at the session maximum",
	)

	pool, _ := w.router.PoolFor(ctx, out.TenantID)
	key, err := identity.ResolveAPIKey(ctx, pool, s.Token, time.Now())
	require.NoError(t, err)
	assert.Equal(t, s.MemberID, key.MemberID)
	otherPool, _ := w.router.PoolFor(ctx, other.TenantID)
	_, err = identity.ResolveAPIKey(ctx, otherPool, s.Token, time.Now())
	assert.Error(t, err, "the key means nothing in another tenant's database")

	_, err = svc.StartSupportSession(ctx, other.TenantID, uuid.New(), "root@platform.io")
	assert.ErrorIs(t, err, identity.ErrSupportGrantInactive, "Beta never gave a grant")
}

func TestSupportSessionAfterTheGrantIsRevokedIsRefused(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	out, svc, _ := tenantWithGrant(t, w)
	pool, _ := w.router.PoolFor(ctx, out.TenantID)
	grants, err := identity.ListSupportGrants(ctx, pool, out.TenantID)
	require.NoError(t, err)
	_, err = identity.RevokeSupportGrant(ctx, pool, out.TenantID, grants[0].ID, time.Now())
	require.NoError(t, err)
	_, err = svc.StartSupportSession(ctx, out.TenantID, uuid.New(), "root@platform.io")
	assert.ErrorIs(t, err, identity.ErrSupportGrantInactive)
}

func TestOwnerRecoveryWaitsThenMovesTheOwnership(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	out, svc, clock := tenantWithGrant(t, w)
	pool, _ := w.router.PoolFor(ctx, out.TenantID)
	successor, _, err := identity.AddMember(ctx, pool, identity.NewMember{
		TenantID: out.TenantID,
		Email:    "cy@acme.io",
		Password: "a-long-password",
	})
	require.NoError(t, err)

	_, admins, err := svc.RequestOwnerRecovery(
		ctx,
		out.TenantID,
		successor.ID,
		uuid.New(),
		"root@platform.io",
		"owner left the company",
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"ann@acme.io"}, admins, "the tenant's admins are told")
	_, _, err = svc.RequestOwnerRecovery(
		ctx,
		out.TenantID,
		successor.ID,
		uuid.New(),
		"root@platform.io",
		"again",
	)
	assert.ErrorIs(t, err, identity.ErrRecoveryPending)

	_, err = svc.CompleteOwnerRecovery(ctx, out.TenantID)
	assert.ErrorIs(t, err, identity.ErrRecoveryNotReady)

	*clock = clock.Add(identity.OwnerRecoveryWait + time.Hour)
	_, err = svc.CompleteOwnerRecovery(ctx, out.TenantID)
	require.NoError(t, err)
	owner, err := identity.OwnerID(ctx, pool, out.TenantID)
	require.NoError(t, err)
	assert.Equal(t, successor.ID, owner)
	roles, _ := rolestore.GetRolesForUser(ctx, pool, out.TenantID, successor.ID)
	assert.Contains(t, roles, permission.RoleAdmin)
}

func TestOwnerRecoveryCanBeCancelledByTheTenant(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	out, svc, _ := tenantWithGrant(t, w)
	pool, _ := w.router.PoolFor(ctx, out.TenantID)
	successor, _, err := identity.AddMember(ctx, pool, identity.NewMember{
		TenantID: out.TenantID,
		Email:    "cy@acme.io",
		Password: "a-long-password",
	})
	require.NoError(t, err)
	_, _, err = svc.RequestOwnerRecovery(
		ctx,
		out.TenantID,
		successor.ID,
		uuid.New(),
		"root@platform.io",
		"owner left",
	)
	require.NoError(t, err)
	_, err = svc.CancelOwnerRecovery(ctx, out.TenantID, out.MemberID)
	require.NoError(t, err)
	_, err = svc.CompleteOwnerRecovery(ctx, out.TenantID)
	assert.ErrorIs(t, err, identity.ErrNoRecovery)
}

func provisionName(id uuid.UUID) string { return fmt.Sprintf("tenant_%x", [16]byte(id)) }
