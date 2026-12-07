// Package resolve answers "which tenant is this request for" at the moment a person signs in, before any
// token exists: by the X-Tenant-ID header, or by the Host. An unknown or inactive tenant is refused, never
// defaulted. The result is a routing hint for the sign-in, not an authorization fact: signing in still needs
// the account's own password in that tenant's database.
package resolve

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/entities"
)

// HeaderTenantID names a tenant by id.
const HeaderTenantID = "X-Tenant-ID"

// ErrUnknown: no active tenant answers to the header or host.
var ErrUnknown = errors.New("no such tenant")

// Resolver looks tenants up in tenant-manager's database.
type Resolver struct{ pool *pgxpool.Pool }

// New builds a Resolver.
func New(pool *pgxpool.Pool) *Resolver { return &Resolver{pool: pool} }

// Resolve prefers the header over the host. Only an active tenant resolves.
func (r *Resolver) Resolve(ctx context.Context, host, header string) (uuid.UUID, error) {
	if header != "" {
		id, err := uuid.Parse(header)
		if err != nil {
			return uuid.Nil, ErrUnknown
		}
		return r.byQuery(
			ctx,
			fmt.Sprintf(
				`SELECT id FROM %s WHERE id = $1 AND state = $2 AND deleted = false`,
				entities.TableName,
			),
			id,
			entities.StateActive,
		)
	}
	h, ok := tenancy.NormalizeHostname(host)
	if !ok {
		return uuid.Nil, ErrUnknown
	}
	return r.byQuery(
		ctx,
		fmt.Sprintf(
			`SELECT id FROM %s WHERE lower(%q) = $1 AND state = $2 AND deleted = false`,
			entities.TableName,
			entities.FieldHostname,
		),
		h,
		entities.StateActive,
	)
}

func (r *Resolver) byQuery(ctx context.Context, sql string, args ...any) (uuid.UUID, error) {
	var id uuid.UUID
	err := r.pool.QueryRow(ctx, sql, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrUnknown
	}
	return id, err
}

// FromRequest resolves the tenant of an HTTP request.
func (r *Resolver) FromRequest(req *http.Request) (uuid.UUID, error) {
	return r.Resolve(req.Context(), req.Host, req.Header.Get(HeaderTenantID))
}
