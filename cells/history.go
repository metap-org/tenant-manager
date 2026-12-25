package cells

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/audit"
	"github.com/metap-org/metap/pkg/kit/standard"

	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
)

// monthsAhead is how many months of history have their table ahead of time.
const monthsAhead = 3

// KeepHistory looks after the history of records (metap's audit trail) in the database of each active and suspended
// tenant. It makes the tables of the next months, as a product that may only read and write rows cannot, and removes months
// that the product has in its storage, if they are more than keep months old. With keep 0 nothing is removed.
// It returns how many months it removed. A tenant that fails does not stop the others, and one that moves has to wait for
// the next day.
func (c *Cells) KeepHistory(ctx context.Context, keep int, now time.Time) (int, error) {
	rows, err := c.Pool.Query(ctx, fmt.Sprintf(
		`SELECT id, coalesce(%q, $1) FROM %s WHERE NOT deleted AND %q IN ($2, $3) AND coalesce(%q, '') = '' AND coalesce(%q, '') = '' ORDER BY id`,
		entities.FieldCell,
		entities.TableName,
		entities.FieldState,
		entities.FieldMovingTo,
		entities.FieldSleep,
	),
		dsn.DefaultCell, entities.StateActive, entities.StateSuspended)
	if err != nil {
		return 0, fmt.Errorf("listing the tenants: %w", err)
	}
	type place struct {
		ID   uuid.UUID
		Cell string
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowToStructByPos[place])
	if err != nil {
		return 0, fmt.Errorf("listing the tenants: %w", err)
	}
	removed := 0
	var failed []error
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			return removed, ctx.Err()
		}
		cell, err := c.named(tenant.Cell)
		if err == nil {
			// Not while it moves: its copy would differ.
			err = c.alone(ctx, tenant.ID, func() error {
				months, err := cell.keepHistory(ctx, tenant.ID, keep, now)
				removed += months
				return err
			})
		}
		if err != nil && !errors.Is(err, ErrBusy) {
			failed = append(failed, fmt.Errorf("tenant %s: %w", tenant.ID, err))
		}
	}
	return removed, errors.Join(failed...)
}

func (c *Cell) keepHistory(
	ctx context.Context,
	id uuid.UUID,
	keep int,
	now time.Time,
) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	address, err := c.DSN(provision.DatabaseName(id))
	if err != nil {
		return 0, err
	}
	// The login of the migrations, as the tables are its own.
	pool, err := pgxpool.New(ctx, address)
	if err != nil {
		return 0, err
	}
	defer pool.Close()
	if _, err := audit.EnsurePartitions(ctx, pool, monthsAhead); err != nil || keep <= 0 {
		return 0, err
	}
	return audit.DropArchived(ctx, pool, audit.MonthsAgo(now, keep))
}

// RunKeepHistory does KeepHistory once a day until ctx ends.
func (c *Cells) RunKeepHistory(ctx context.Context, keep int) {
	for {
		removed, err := c.KeepHistory(ctx, keep, time.Now())
		if err != nil && ctx.Err() == nil {
			slog.Error("tenant-manager: the history of some tenants", standard.LogError, err)
		}
		if removed > 0 {
			slog.Info("tenant-manager: old history is only in the storage now", "months", removed)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}
