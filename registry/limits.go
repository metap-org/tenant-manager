package registry

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/metap-org/tenant-manager/entities"
)

// ErrNoTenant: no such tenant, or it was deleted.
var ErrNoTenant = errors.New("no such tenant")

var limitName = regexp.MustCompile(`^[a-z][a-zA-Z0-9]{0,59}$`)

// Limits are those of a tenant that differ from what the product gives everybody. metap asks for them next to
// Get (tenancy.TenantLimits).
func (r *Registry) Limits(ctx context.Context, id uuid.UUID) (map[string]int64, error) {
	var limits map[string]int64
	err := r.pool.QueryRow(
		ctx,
		fmt.Sprintf(
			`SELECT %q FROM %s WHERE id = $1 AND deleted = false`,
			entities.FieldLimits,
			entities.TableName,
		),
		id,
	).Scan(&limits)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoTenant
	}
	return limits, err
}

// SetLimits changes the limits of a tenant that change names and keeps the others. nil takes one away, so that
// the tenant has what the product gives everybody, and 0 is no limit at all. It returns all that are set after
// it. The product knows of a change within half a minute.
//
// Which names mean something is up to metap (requestsPerSecond) and the product: nobody here can
// tell a wrong one.
func (r *Registry) SetLimits(
	ctx context.Context,
	id uuid.UUID,
	change map[string]*int64,
) (map[string]int64, error) {
	for name, limit := range change {
		if !limitName.MatchString(name) {
			return nil, fmt.Errorf("%q is no name of a limit", name)
		}
		if limit != nil && *limit < 0 {
			return nil, fmt.Errorf("%s: a limit is 0 or more", name)
		}
	}
	if change == nil {
		change = map[string]*int64{}
	}
	var limits map[string]int64
	err := r.pool.QueryRow(
		ctx,
		fmt.Sprintf(
			`UPDATE %[1]s SET %[2]q = nullif(jsonb_strip_nulls(coalesce(%[2]q, '{}') || $2::jsonb), '{}'),
				version = version + 1, updated_at = now()
			WHERE id = $1 AND deleted = false AND %[3]q <> $3 RETURNING %[2]q`,
			entities.TableName,
			entities.FieldLimits,
			entities.FieldState,
		),
		id,
		change,
		entities.StateDeleted,
	).Scan(&limits)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoTenant
	}
	return limits, err
}
