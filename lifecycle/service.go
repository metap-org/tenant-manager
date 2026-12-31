// Package lifecycle is what a tenant's own services ask tenant-manager about their workspace: schedule
// or cancel its deletion, read its name, find the workspace behind a hostname. It implements metap's
// tenancy.WorkspaceLifecycle twice: Service works on tenant-manager's database (and runs the purge sweep),
// Client calls tenant-manager's /lifecycle routes from a product service.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/kit/standard"
	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/resolve"
)

// ErrState: the tenant is not in a state that allows this (a deletion already scheduled, none to cancel,
// the retention already run out, no such tenant).
var ErrState = tenancy.ErrWrongState

// Databases is the part of provision.Provisioner the drop sweep uses.
type Databases interface {
	// Existing lists the tenants that have a database on the server.
	Existing(ctx context.Context) ([]uuid.UUID, error)
	Drop(ctx context.Context, id uuid.UUID) error
}

// Retired is what Databases may also offer: the databases that moving a tenant to another cell left behind.
type Retired interface {
	DropRetired(ctx context.Context, before time.Time) ([]string, error)
}

// Files is the storage of a product. The storage.TenantRemover of metap is one.
type Files interface {
	// StoredTenants lists the tenants that have files.
	StoredTenants(ctx context.Context) ([]uuid.UUID, error)
	// DeleteTenant removes all files of a tenant and returns how many there were.
	DeleteTenant(ctx context.Context, tenant uuid.UUID) (int, error)
}

// Service works on tenant-manager's own database.
type Service struct {
	Pool *pgxpool.Pool
	// Databases and DropAfter turn on dropping the database of a deleted tenant (RunPurge does it each
	// sweep). Both must be set; the zero value drops nothing, which is the default.
	Databases Databases
	DropAfter time.Duration
	// Maker makes workspaces for people who are signed in (POST /workspaces). nil makes none.
	Maker Maker
}

var _ tenancy.WorkspaceLifecycle = (*Service)(nil)

func (s *Service) table() string { return entities.TableName }

// RequestDeletion suspends an active tenant and schedules its deletion for now+retention. A tenant with a
// deletion already scheduled, or one that is not active, is refused (ErrState).
func (s *Service) RequestDeletion(
	ctx context.Context,
	tenant uuid.UUID,
	now time.Time,
	retention time.Duration,
) error {
	tag, err := s.Pool.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET %q = $2, %q = $3, %q = $4, updated_at = now(), version = version + 1
		 WHERE id = $1 AND deleted = false AND %q = $5 AND %q IS NULL`,
		s.table(),
		entities.FieldState,
		entities.FieldDeletionRequestedAt,
		entities.FieldDeletionEffectiveAt,
		entities.FieldState,
		entities.FieldDeletionEffectiveAt,
	),
		tenant, entities.StateSuspended, now, now.Add(retention), entities.StateActive)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrState
	}
	return nil
}

// CancelDeletion reopens a tenant whose deletion is scheduled and has not taken effect yet.
func (s *Service) CancelDeletion(ctx context.Context, tenant uuid.UUID, now time.Time) error {
	tag, err := s.Pool.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET %q = $2, %q = NULL, %q = NULL, updated_at = now(), version = version + 1
		 WHERE id = $1 AND deleted = false AND %q = $3 AND %q > $4`,
		s.table(),
		entities.FieldState,
		entities.FieldDeletionRequestedAt,
		entities.FieldDeletionEffectiveAt,
		entities.FieldState,
		entities.FieldDeletionEffectiveAt,
	),
		tenant, entities.StateActive, entities.StateSuspended, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrState
	}
	return nil
}

// Name is the tenant's name, "" when there is none.
func (s *Service) Name(ctx context.Context, tenant uuid.UUID) string {
	var name string
	_ = s.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT %q FROM %s WHERE id = $1 AND deleted = false`,
		entities.FieldName, s.table()), tenant).Scan(&name)
	return name
}

// TenantForHostname is the active tenant answering on host.
func (s *Service) TenantForHostname(ctx context.Context, host string) (uuid.UUID, bool, error) {
	id, err := resolve.New(s.Pool).Resolve(ctx, host, "")
	if errors.Is(err, resolve.ErrUnknown) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return id, true, nil
}

// PurgeDue marks deleted every suspended tenant whose retention has run out and returns their ids. It
// changes the registry state only (the router refuses a deleted tenant for good); dropping a tenant's
// database is DropExpired, off unless Service.DropAfter is set.
func (s *Service) PurgeDue(ctx context.Context, now time.Time) ([]uuid.UUID, error) {
	rows, err := s.Pool.Query(ctx, fmt.Sprintf(
		`UPDATE %s SET %q = $2, deleted = true, updated_at = now(), version = version + 1
		 WHERE deleted = false AND %q = $3 AND %q IS NOT NULL AND %q <= $1 RETURNING id`,
		s.table(),
		entities.FieldState,
		entities.FieldState,
		entities.FieldDeletionEffectiveAt,
		entities.FieldDeletionEffectiveAt,
	),
		now, entities.StateDeleted, entities.StateSuspended)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// DropExpired drops the database of every tenant that is deleted and has been for at least grace: those
// whose retention ran out (PurgeDue) and those a failed signup left behind. A database whose tenant has no
// row, or whose row is in any other state, is never touched. It returns the tenants whose database it dropped.
func (s *Service) DropExpired(
	ctx context.Context,
	dbs Databases,
	now time.Time,
	grace time.Duration,
) ([]uuid.UUID, error) {
	existing, err := dbs.Existing(ctx)
	if err != nil {
		return nil, err
	}
	var dropped []uuid.UUID
	for _, id := range existing {
		var state string
		var since time.Time
		err := s.Pool.QueryRow(ctx, fmt.Sprintf(
			`SELECT %q, updated_at FROM %s WHERE id = $1`, entities.FieldState, s.table()), id).
			Scan(&state, &since)
		if errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("tenant database has no tenant row; left alone", "tenant_id", id)
			continue
		}
		if err != nil {
			return dropped, err
		}
		if state != entities.StateDeleted || since.After(now.Add(-grace)) {
			continue
		}
		if err := dbs.Drop(ctx, id); err != nil {
			return dropped, err
		}
		dropped = append(dropped, id)
	}
	return dropped, nil
}

// RemoveExpiredFiles removes the files of every tenant that is deleted and has been for at least grace, by the
// rule of DropExpired: a tenant without a row, or in any other state, is never touched. Files are in the storage
// of the product, which this service does not know, so the product calls it. It returns the tenants that had
// objects. A tenant that fails does not stop the others, and comes again with the next sweep.
func (s *Service) RemoveExpiredFiles(
	ctx context.Context,
	files Files,
	now time.Time,
	grace time.Duration,
) ([]uuid.UUID, error) {
	stored, err := files.StoredTenants(ctx)
	if err != nil || len(stored) == 0 {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, fmt.Sprintf(
		`SELECT id FROM %s WHERE id = ANY($1) AND %q = $2 AND updated_at <= $3 ORDER BY id`,
		s.table(), entities.FieldState), stored, entities.StateDeleted, now.Add(-grace))
	if err != nil {
		return nil, err
	}
	expired, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, err
	}
	var (
		removed []uuid.UUID
		failed  []error
	)
	for _, id := range expired {
		objects, err := files.DeleteTenant(ctx, id)
		if err != nil {
			failed = append(failed, fmt.Errorf("tenant %s: %w", id, err))
		}
		if objects > 0 {
			removed = append(removed, id)
		}
	}
	return removed, errors.Join(failed...)
}

// RunRemoveFiles does RemoveExpiredFiles once at start and then every interval until ctx ends. Several processes
// may do it at once.
func (s *Service) RunRemoveFiles(
	ctx context.Context,
	files Files,
	grace, interval time.Duration,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		removed, err := s.RemoveExpiredFiles(ctx, files, time.Now(), grace)
		if err != nil && ctx.Err() == nil {
			slog.Error("removing the files of deleted tenants failed", standard.LogError, err)
		}
		for _, id := range removed {
			slog.Info("files of a deleted tenant removed", "tenant_id", id)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunPurge sweeps once at start and then every interval until ctx ends.
func (s *Service) RunPurge(ctx context.Context, interval time.Duration) {
	slog.Info("tenant deletion sweep running", "interval_secs", int(interval.Seconds()))
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		ids, err := s.PurgeDue(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			slog.Error("tenant deletion sweep failed", standard.LogError, err)
		}
		for _, id := range ids {
			slog.Info("tenant deleted: retention ran out", "tenant_id", id)
		}
		if s.Databases != nil && s.DropAfter > 0 {
			dropped, err := s.DropExpired(ctx, s.Databases, time.Now(), s.DropAfter)
			if err != nil && ctx.Err() == nil {
				slog.Error("tenant database drop sweep failed", standard.LogError, err)
			}
			for _, id := range dropped {
				slog.Info("tenant database dropped", "tenant_id", id)
			}
			if moved, ok := s.Databases.(Retired); ok {
				names, err := moved.DropRetired(ctx, time.Now().Add(-s.DropAfter))
				if err != nil && ctx.Err() == nil {
					slog.Error("dropping databases of moved tenants failed", standard.LogError, err)
				}
				for _, name := range names {
					slog.Info("old database of a moved tenant dropped", "database", name)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
