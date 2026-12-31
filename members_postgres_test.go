//go:build integration

package tenantmanager_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/auth/identity"

	"github.com/metap-org/tenant-manager/lifecycle"
	"github.com/metap-org/tenant-manager/registry"
	"github.com/metap-org/tenant-manager/signup"
)

func TestAPersonMakesWorkspacesAndSeesThem(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	signups := w.signups()
	signups.BaseDomain = "app.example.com"
	server := httptest.NewServer(http.StripPrefix("/lifecycle",
		lifecycle.Handler(&lifecycle.Service{Pool: w.pool, Maker: signups}, "secret")))
	t.Cleanup(server.Close)
	client := &lifecycle.Client{BaseURL: server.URL, Secret: "secret"}
	make := func(name, address string) (*lifecycle.Workspace, error) {
		out, err := client.Make(ctx, lifecycle.NewWorkspace{
			Email: "Ann@Acme.io", DisplayName: "Ann", Name: name, Address: address,
		})
		if err == nil {
			t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), out.TenantID) })
		}
		return out, err
	}
	refused := func(err error) string {
		var got *action.Error
		require.ErrorAs(t, err, &got)
		return got.Code
	}

	acme, err := make("Acme", "acme")
	require.NoError(t, err)
	assert.Equal(t, "acme.app.example.com", acme.Hostname)
	_, err = make("Acme", "acme-2")
	assert.Equal(t, signup.CodeNameTaken, refused(err))
	_, err = make("Acme 2", "acme")
	assert.Equal(t, signup.CodeAddressTaken, refused(err))
	_, err = make("Acme 2", "accounts")
	assert.Equal(t, signup.CodeAddressInvalid, refused(err))

	// The owner has no password there, and is in the list at once.
	pool, err := w.router.PoolFor(ctx, acme.TenantID)
	require.NoError(t, err)
	owner, err := identity.MemberByEmail(ctx, pool, acme.TenantID, "ann@acme.io")
	require.NoError(t, err)
	id, err := identity.OwnerID(ctx, pool, acme.TenantID)
	require.NoError(t, err)
	assert.Equal(t, owner.ID, id)
	var password *string
	require.NoError(
		t,
		pool.QueryRow(ctx, `SELECT password_hash FROM meta_users WHERE id = $1`, id).
			Scan(&password),
	)
	assert.Nil(t, password)
	all, err := client.WorkspacesOf(ctx, "ANN@acme.io")
	require.NoError(t, err)
	assert.Equal(t, []lifecycle.Workspace{*acme}, all)

	// What was refused does not count, and the sixth of a day is refused.
	_, err = w.pool.Exec(ctx, `INSERT INTO tm.tm_workspace_makers (tenant_id, email)
		SELECT gen_random_uuid(), 'ann@acme.io' FROM generate_series(1, $1)`, signup.MaxMadePerDay-1)
	require.NoError(t, err)
	_, err = make("Acme 3", "acme-3")
	assert.Equal(t, signup.CodeTooMany, refused(err))
}

func TestAWorkspaceReportsItsMembers(t *testing.T) {
	w := newWorld(t)
	ctx, now := t.Context(), time.Now()
	signups := w.signups()
	signups.BaseDomain = "app.example.com"
	made, err := signups.Make(
		ctx,
		lifecycle.NewWorkspace{Email: "ann@acme.io", Name: "Acme", Address: "acme"},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.provisioner.Drop(context.Background(), made.TenantID) })
	server := httptest.NewServer(http.StripPrefix("/lifecycle",
		lifecycle.Handler(&lifecycle.Service{Pool: w.pool}, "secret")))
	t.Cleanup(server.Close)
	client := &lifecycle.Client{BaseURL: server.URL, Secret: "secret"}
	states := func(email string) (out []string) {
		all, err := client.WorkspacesOf(ctx, email)
		require.NoError(t, err)
		for _, one := range all {
			out = append(out, one.Name+" "+one.State)
		}
		return out
	}

	require.NoError(t, client.ReportMembers(ctx, made.TenantID, now.Add(time.Minute),
		map[string]string{"ann@acme.io": "active", "bob@acme.io": "invited"}))
	assert.Equal(t, []string{"Acme invited"}, states("bob@acme.io"))
	// An older report comes late: it changes nothing.
	require.NoError(
		t,
		client.ReportMembers(ctx, made.TenantID, now, map[string]string{"bob@acme.io": "active"}),
	)
	assert.Equal(t, []string{"Acme active"}, states("ann@acme.io"))
	assert.Equal(t, []string{"Acme invited"}, states("bob@acme.io"))
	require.NoError(t, client.ReportMembers(ctx, made.TenantID, now.Add(2*time.Minute),
		map[string]string{"bob@acme.io": "active"}))
	assert.Empty(t, states("ann@acme.io"))
	assert.Equal(t, []string{"Acme active"}, states("bob@acme.io"))

	// A workspace that waits to be deleted is in no list, and one that makes no workspaces says so.
	require.NoError(
		t,
		(&lifecycle.Service{Pool: w.pool}).RequestDeletion(ctx, made.TenantID, now, time.Hour),
	)
	assert.Empty(t, states("bob@acme.io"))
	_, err = client.Make(
		ctx,
		lifecycle.NewWorkspace{Email: "ann@acme.io", Name: "Beta", Address: "beta"},
	)
	assert.ErrorContains(t, err, "501")
	assert.Error(t, client.ReportMembers(ctx, uuid.New(), now.Add(48*time.Hour), nil))
}

func TestTheProductMayReportMembers(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	role := "product_" + uuid.NewString()[:8]
	_, err := w.pool.Exec(ctx, `CREATE ROLE `+role)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = w.pool.Exec(context.Background(), `DROP OWNED BY `+role)
		_, _ = w.pool.Exec(context.Background(), `DROP ROLE `+role)
	})
	require.NoError(t, registry.Grant(ctx, w.pool, role))
	config := w.pool.Config()
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE `+role)
		return err
	}
	product, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	defer product.Close()
	s := &lifecycle.Service{Pool: product}
	id, now := uuid.New(), time.Now()
	require.NoError(t, s.ReportMembers(ctx, id, now, map[string]string{"ann@acme.io": "invited"}))
	require.NoError(
		t,
		s.ReportMembers(ctx, id, now.Add(time.Second), map[string]string{"bob@acme.io": "active"}),
	)
	_, err = product.Exec(ctx, `SELECT 1 FROM tm.tm_workspace_makers`)
	assert.Error(t, err)
}
