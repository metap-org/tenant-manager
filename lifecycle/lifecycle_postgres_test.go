//go:build integration

package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/tenancy"
	"github.com/metap-org/metap/pkg/testkit"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/lifecycle"
	"github.com/metap-org/tenant-manager/migrations"
	"github.com/metap-org/tenant-manager/provision"
)

func setup(t *testing.T) (*pgxpool.Pool, *lifecycle.Service) {
	t.Helper()
	pool := testkit.NewPostgres(t)
	_, err := dbmigrate.Product{
		Name: "tenant-manager",
		FS:   migrations.FS,
	}.Up(context.Background(), pool)
	require.NoError(t, err)
	return pool, &lifecycle.Service{Pool: pool}
}

func addTenant(t *testing.T, pool *pgxpool.Pool, name, state, hostname string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var host any
	if hostname != "" {
		host = hostname
	}
	_, err := pool.Exec(
		context.Background(),
		fmt.Sprintf(
			`INSERT INTO %s (id, name, state, hostname) VALUES ($1,$2,$3,$4)`,
			entities.TableName,
		),
		id,
		name,
		state,
		host,
	)
	require.NoError(t, err)
	return id
}

func stateOf(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(
		t,
		pool.QueryRow(context.Background(), fmt.Sprintf(`SELECT state FROM %s WHERE id = $1`, entities.TableName), id).
			Scan(&s),
	)
	return s
}

func TestADeletionSuspendsThenCancelsOrPurges(t *testing.T) {
	pool, svc := setup(t)
	ctx := context.Background()
	now := time.Now()
	id := addTenant(t, pool, "Acme", entities.StateActive, "")

	require.NoError(t, svc.RequestDeletion(ctx, id, now, time.Hour))
	assert.Equal(t, entities.StateSuspended, stateOf(t, pool, id))
	assert.ErrorIs(
		t,
		svc.RequestDeletion(ctx, id, now, time.Hour),
		lifecycle.ErrState,
		"one deletion at a time",
	)

	require.NoError(t, svc.CancelDeletion(ctx, id, now))
	assert.Equal(t, entities.StateActive, stateOf(t, pool, id))
	assert.ErrorIs(t, svc.CancelDeletion(ctx, id, now), lifecycle.ErrState, "nothing to cancel")

	// Before the retention runs out the purge leaves it alone; after, the tenant is deleted and cannot be reopened.
	require.NoError(t, svc.RequestDeletion(ctx, id, now, time.Hour))
	ids, err := svc.PurgeDue(ctx, now.Add(30*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, ids)
	ids, err = svc.PurgeDue(ctx, now.Add(2*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{id}, ids)
	assert.Equal(t, entities.StateDeleted, stateOf(t, pool, id))
	assert.ErrorIs(t, svc.CancelDeletion(ctx, id, now.Add(3*time.Hour)), lifecycle.ErrState)

	// A tenant that is not active, or unknown, is refused.
	pending := addTenant(t, pool, "Pending", entities.StateProvisioning, "")
	assert.ErrorIs(t, svc.RequestDeletion(ctx, pending, now, time.Hour), lifecycle.ErrState)
	assert.ErrorIs(t, svc.RequestDeletion(ctx, uuid.New(), now, time.Hour), lifecycle.ErrState)
}

func TestACancelAfterTheRetentionIsRefusedEvenBeforeTheSweepRuns(t *testing.T) {
	pool, svc := setup(t)
	ctx := context.Background()
	id := addTenant(t, pool, "Acme", entities.StateActive, "")
	now := time.Now()
	require.NoError(t, svc.RequestDeletion(ctx, id, now, time.Hour))
	assert.ErrorIs(t, svc.CancelDeletion(ctx, id, now.Add(2*time.Hour)), lifecycle.ErrState)
}

func TestAProductServiceReachesTheLifecycleOverHTTPWithTheSharedSecret(t *testing.T) {
	pool, svc := setup(t)
	ctx := context.Background()
	id := addTenant(t, pool, "Acme Ltd", entities.StateActive, "acme.example.test")
	srv := httptest.NewServer(http.StripPrefix("/lifecycle", lifecycle.Handler(svc, "s3cret")))
	t.Cleanup(srv.Close)
	client := &lifecycle.Client{
		BaseURL: srv.URL,
		Secret:  "s3cret",
	}

	assert.Equal(t, "Acme Ltd", client.Name(ctx, id))
	got, found, err := client.TenantForHostname(ctx, "acme.example.test")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, id, got)
	_, found, err = client.TenantForHostname(ctx, "nobody.example.test")
	require.NoError(t, err)
	assert.False(t, found, "an unknown hostname is not an error")

	require.NoError(t, client.RequestDeletion(ctx, id, time.Now(), 24*time.Hour))
	assert.Equal(t, entities.StateSuspended, stateOf(t, pool, id))
	assert.ErrorIs(t, client.RequestDeletion(ctx, id, time.Now(), 24*time.Hour), lifecycle.ErrState)
	require.NoError(t, client.CancelDeletion(ctx, id, time.Now()))
	assert.Equal(t, entities.StateActive, stateOf(t, pool, id))

	// Without the right secret nothing is served, and nothing changes.
	for _, secret := range []string{"", "wrong"} {
		bad := &lifecycle.Client{
			BaseURL: srv.URL,
			Secret:  secret,
		}
		assert.Error(t, bad.RequestDeletion(ctx, id, time.Now(), time.Hour))
		assert.Equal(t, "", bad.Name(ctx, id))
	}
	assert.Equal(t, entities.StateActive, stateOf(t, pool, id))
}

func TestWithoutASecretConfiguredNothingIsServed(t *testing.T) {
	_, svc := setup(t)
	srv := httptest.NewServer(http.StripPrefix("/lifecycle", lifecycle.Handler(svc, "")))
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/lifecycle/tenants/" + uuid.NewString())
	require.NoError(t, err)
	res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode)
}

// The wire contract metap relies on: status codes and bodies of /lifecycle, and that a refusal for the
// tenant's state reaches a product as the one shared sentinel (tenancy.ErrWrongState), never as text.
func TestTheLifecycleWireContract(t *testing.T) {
	pool, svc := setup(t)
	id := addTenant(t, pool, "Acme", entities.StateActive, "acme.example.test")
	srv := httptest.NewServer(http.StripPrefix("/lifecycle", lifecycle.Handler(svc, "s3cret")))
	t.Cleanup(srv.Close)
	call := func(method, path, body string) (int, string) {
		req, err := http.NewRequest(method, srv.URL+"/lifecycle"+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer s3cret")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	status, body := call(http.MethodGet, "/tenants/"+id.String(), "")
	assert.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{"data":{"name":"Acme"}}`, body)

	status, body = call(http.MethodGet, "/hostnames/acme.example.test", "")
	assert.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{"data":{"tenantId":"`+id.String()+`"}}`, body)
	status, _ = call(http.MethodGet, "/hostnames/nobody.example.test", "")
	assert.Equal(t, http.StatusNotFound, status)

	status, _ = call(http.MethodGet, "/tenants/not-a-uuid", "")
	assert.Equal(t, http.StatusBadRequest, status)
	for _, bad := range []string{`{}`, `{"retentionSeconds":0}`, `{"retentionSeconds":99999999999}`} {
		status, _ = call(http.MethodPost, "/tenants/"+id.String()+"/deletion", bad)
		assert.Equal(t, http.StatusBadRequest, status, bad)
	}
	assert.Equal(t, entities.StateActive, stateOf(t, pool, id), "a refused request changes nothing")

	status, _ = call(
		http.MethodPost,
		"/tenants/"+id.String()+"/deletion",
		`{"retentionSeconds":3600}`,
	)
	assert.Equal(t, http.StatusNoContent, status)
	status, body = call(
		http.MethodPost,
		"/tenants/"+id.String()+"/deletion",
		`{"retentionSeconds":3600}`,
	)
	assert.Equal(t, http.StatusConflict, status)
	assert.Contains(t, body, `"code"`)

	client := &lifecycle.Client{
		BaseURL: srv.URL,
		Secret:  "s3cret",
	}
	err := client.RequestDeletion(context.Background(), id, time.Now(), time.Hour)
	assert.ErrorIs(
		t,
		err,
		tenancy.ErrWrongState,
		"a conflict reaches the product as the shared sentinel",
	)
	require.NoError(t, client.CancelDeletion(context.Background(), id, time.Now()))
	err = client.CancelDeletion(context.Background(), id, time.Now())
	assert.ErrorIs(t, err, tenancy.ErrWrongState)

	srv.Close()
	err = client.RequestDeletion(context.Background(), id, time.Now(), time.Hour)
	require.Error(t, err)
	assert.NotErrorIs(
		t,
		err,
		tenancy.ErrWrongState,
		"an unreachable service is not a state conflict",
	)
}

func newProvisioner(t *testing.T) *provision.Provisioner {
	t.Helper()
	admin, err := pgxpool.New(context.Background(), testkit.NewDatabaseURL(t))
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	return &provision.Provisioner{
		Admin:   admin,
		DSN:     func(string) (string, error) { return "unused", nil },
		Migrate: func(context.Context, string) error { return nil },
	}
}

func hasDatabase(t *testing.T, p *provision.Provisioner, id uuid.UUID) bool {
	t.Helper()
	ids, err := p.Existing(context.Background())
	require.NoError(t, err)
	return slices.Contains(ids, id)
}

func TestDropExpiredDropsOnlyDeletedTenantsPastTheGrace(t *testing.T) {
	pool, svc := setup(t)
	ctx := context.Background()
	p := newProvisioner(t)
	now := time.Now()

	deleted := addTenant(t, pool, "Gone", entities.StateDeleted, "")
	fresh := addTenant(t, pool, "Fresh", entities.StateDeleted, "")
	active := addTenant(t, pool, "Live", entities.StateActive, "")
	suspended := addTenant(t, pool, "Pending deletion", entities.StateSuspended, "")
	noRow := uuid.New()
	for _, id := range []uuid.UUID{deleted, fresh, active, suspended, noRow} {
		_, err := p.Provision(ctx, id)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Drop(context.Background(), id) })
	}
	_, err := pool.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET updated_at = $2 WHERE id = $1`,
		entities.TableName,
	), deleted, now.Add(-48*time.Hour))
	require.NoError(t, err)

	dropped, err := svc.DropExpired(ctx, p, now, 24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{deleted}, dropped)

	assert.False(t, hasDatabase(t, p, deleted), "deleted past the grace: dropped")
	assert.True(t, hasDatabase(t, p, fresh), "deleted inside the grace: kept")
	assert.True(t, hasDatabase(t, p, active), "active: never touched")
	assert.True(t, hasDatabase(t, p, suspended), "suspended (deletion pending): never touched")
	assert.True(t, hasDatabase(t, p, noRow), "no tenant row: never touched")

	dropped, err = svc.DropExpired(ctx, p, now, 24*time.Hour)
	require.NoError(t, err)
	assert.Empty(t, dropped, "a second sweep has nothing left to do")
}

// shelf is the storage of a product: how many files each tenant has.
type shelf struct {
	files map[uuid.UUID]int
	stuck uuid.UUID
}

func (s *shelf) StoredTenants(context.Context) ([]uuid.UUID, error) {
	return slices.Collect(maps.Keys(s.files)), nil
}

func (s *shelf) DeleteTenant(_ context.Context, tenant uuid.UUID) (int, error) {
	if tenant == s.stuck {
		return 0, errors.New("the storage says no")
	}
	n := s.files[tenant]
	s.files[tenant] = 0 // the storage may go on naming the tenant
	return n, nil
}

func TestFilesGoOnlyWithATenantThatIsDeletedPastTheGrace(t *testing.T) {
	pool, svc := setup(t)
	ctx := context.Background()
	now := time.Now()
	const grace = 24 * time.Hour
	long := func(state string) uuid.UUID {
		id := addTenant(t, pool, uuid.NewString(), state, "")
		_, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET updated_at = $2 WHERE id = $1`, entities.TableName),
			id, now.Add(-2*grace))
		require.NoError(t, err)
		return id
	}
	deleted, stuck := long(entities.StateDeleted), long(entities.StateDeleted)
	stays := []uuid.UUID{
		long(entities.StateActive), long(entities.StateSuspended), long(entities.StateProvisioning),
		addTenant(t, pool, "Fresh", entities.StateDeleted, ""), uuid.New(), uuid.Nil,
	}
	files := &shelf{files: map[uuid.UUID]int{deleted: 3, stuck: 4}, stuck: stuck}
	for _, id := range stays {
		files.files[id] = 1
	}

	removed, err := svc.RemoveExpiredFiles(ctx, files, now, grace)
	assert.ErrorContains(t, err, stuck.String())
	assert.Equal(t, []uuid.UUID{deleted}, removed, "one that fails does not stop the others")
	files.stuck = uuid.Nil
	removed, err = svc.RemoveExpiredFiles(ctx, files, now, grace)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{stuck}, removed)
	removed, err = svc.RemoveExpiredFiles(ctx, files, now, grace)
	require.NoError(t, err)
	assert.Empty(t, removed)
	for _, id := range stays {
		assert.Equal(t, 1, files.files[id], id)
	}
}

// The whole way of a mistake: asked for, cancelled on the last day, and no sweep took anything.
func TestAWorkspaceThatComesBackHasItsFiles(t *testing.T) {
	pool, svc := setup(t)
	ctx := context.Background()
	asked := time.Now().Add(-tenancy.DefaultDeletionRetention + time.Hour)
	id := addTenant(t, pool, "Acme", entities.StateActive, "")
	files := &shelf{files: map[uuid.UUID]int{id: 2}}
	require.NoError(t, svc.RequestDeletion(ctx, id, asked, tenancy.DefaultDeletionRetention))
	for _, step := range []func() error{
		func() error { return nil },
		func() error { return svc.CancelDeletion(ctx, id, time.Now()) },
	} {
		require.NoError(t, step())
		purged, err := svc.PurgeDue(ctx, time.Now())
		require.NoError(t, err)
		assert.Empty(t, purged)
		_, err = svc.RemoveExpiredFiles(ctx, files, time.Now().Add(time.Hour), time.Second)
		require.NoError(t, err)
	}
	assert.Equal(t, entities.StateActive, stateOf(t, pool, id))
	assert.Equal(t, 2, files.files[id])
}
