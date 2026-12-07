// Package platform is what a platform admin does inside a tenant's own database: open a support session
// under the grant the tenant's admin gave, and hand the tenant's ownership to someone else after a waiting
// period. The tables are metap's (meta_support_grants, meta_owner_recoveries ...) in the tenant's
// database; this package only reaches them through the tenant's pool. It touches no other tenant.
package platform

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/permission"
	"github.com/metap-org/metap/pkg/permission/rolestore"
)

// TenantPool returns the pool of one tenant's database (tenancy.Router.PoolFor). It refuses a tenant that
// is suspended or unknown.
type TenantPool func(ctx context.Context, tenant uuid.UUID) (*pgxpool.Pool, error)

// Service runs the platform operations.
type Service struct {
	Pool TenantPool
	Now  func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// SupportSession is a started support session; Token is the key, shown once.
type SupportSession struct {
	GrantID   uuid.UUID
	MemberID  uuid.UUID
	Role      string
	Token     string
	ExpiresAt time.Time
}

// sessionExpiry is when a session's key ends: the grant's end, never later than
// identity.SupportSessionMaxHours from now.
func sessionExpiry(grantEnds, now time.Time) time.Time {
	limit := now.Add(time.Duration(identity.SupportSessionMaxHours) * time.Hour)
	if grantEnds.Before(limit) {
		return grantEnds
	}
	return limit
}

// StartSupportSession creates a service account "Support: <email>" in the tenant holding exactly the
// role of the tenant admin's newest active grant, with an API key that ends with the grant and at most
// SupportSessionMaxHours from now. The tenant's admin can see the account in its own service-account list.
func (s *Service) StartSupportSession(
	ctx context.Context,
	tenant, by uuid.UUID,
	byEmail string,
) (*SupportSession, error) {
	pool, err := s.Pool(ctx, tenant)
	if err != nil {
		return nil, err
	}
	now := s.now()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	grant, err := identity.LatestActiveSupportGrant(ctx, tx, tenant, now)
	if errors.Is(err, identity.ErrNotFound) {
		return nil, identity.ErrSupportGrantInactive
	}
	if err != nil {
		return nil, err
	}
	if !grant.Active(now) {
		return nil, identity.ErrSupportGrantInactive
	}
	member, err := identity.CreateServiceAccount(ctx, tx, tenant, "Support: "+byEmail, nil)
	if err != nil {
		return nil, err
	}
	if err := rolestore.AssignRole(ctx, tx, tenant, member.ID, grant.Role, nil); err != nil {
		return nil, err
	}
	expires := sessionExpiry(grant.ExpiresAt, now)
	token, key, err := identity.CreateAPIKey(
		ctx,
		tx,
		identity.NewAPIKey{
			TenantID:  tenant,
			MemberID:  member.ID,
			Name:      "support session",
			ExpiresAt: &expires,
		},
		now,
	)
	if err != nil {
		return nil, err
	}
	if err := identity.RecordSupportSession(ctx, tx, identity.SupportSession{
		GrantID:        grant.ID,
		MemberID:       member.ID,
		KeyID:          key.ID,
		StartedBy:      by,
		StartedByEmail: byEmail,
		StartedAt:      now,
	}, tenant); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &SupportSession{
		GrantID:   grant.ID,
		MemberID:  member.ID,
		Role:      grant.Role,
		Token:     token,
		ExpiresAt: expires,
	}, nil
}

// RequestOwnerRecovery records that the platform wants newOwner (a member of the tenant) to become its owner.
// It completes only after identity.OwnerRecoveryWait, during which the tenant's admins can cancel it. It returns
// the recovery and the addresses of the tenant's admins, who should be told.
func (s *Service) RequestOwnerRecovery(
	ctx context.Context,
	tenant, newOwner, by uuid.UUID,
	byEmail, reason string,
) (*identity.OwnerRecovery, []string, error) {
	pool, err := s.Pool(ctx, tenant)
	if err != nil {
		return nil, nil, err
	}
	m, err := identity.GetMember(ctx, pool, tenant, newOwner)
	if err != nil {
		return nil, nil, fmt.Errorf("the new owner: %w", err)
	}
	if m.Status != identity.StatusActive {
		return nil, nil, fmt.Errorf("the new owner must be an active member")
	}
	r, err := identity.RequestOwnerRecovery(
		ctx,
		pool,
		identity.RecoveryRequest{
			TenantID:    tenant,
			NewOwner:    newOwner,
			RequestedBy: by,
			Email:       byEmail,
			Reason:      reason,
		},
		s.now(),
	)
	if err != nil {
		return nil, nil, err
	}
	return r, s.adminEmails(ctx, pool, tenant), nil
}

// CompleteOwnerRecovery moves the ownership once the waiting period has passed: the new owner becomes an
// admin and the owner. It returns the recovery and the new owner's address.
func (s *Service) CompleteOwnerRecovery(
	ctx context.Context,
	tenant uuid.UUID,
) (*identity.OwnerRecovery, error) {
	pool, err := s.Pool(ctx, tenant)
	if err != nil {
		return nil, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	r, err := identity.CompleteOwnerRecovery(ctx, tx, tenant, s.now())
	if err != nil {
		return r, err
	}
	if err := rolestore.AssignRole(
		ctx,
		tx,
		tenant,
		r.NewOwnerMember,
		permission.RoleAdmin,
		nil,
	); err != nil {
		return nil, err
	}
	if err := identity.SetOwner(ctx, tx, tenant, r.NewOwnerMember); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// CancelOwnerRecovery cancels the pending recovery.
func (s *Service) CancelOwnerRecovery(
	ctx context.Context,
	tenant, by uuid.UUID,
) (*identity.OwnerRecovery, error) {
	pool, err := s.Pool(ctx, tenant)
	if err != nil {
		return nil, err
	}
	return identity.CancelOwnerRecovery(ctx, pool, tenant, by, s.now())
}

// adminEmails are the addresses of the tenant's admins; a failure to read them is not worth failing for.
func (s *Service) adminEmails(ctx context.Context, db identity.DBTX, tenant uuid.UUID) []string {
	ids, err := rolestore.UsersWithRole(ctx, db, tenant, permission.RoleAdmin)
	if err != nil {
		return nil
	}
	var out []string
	for _, id := range ids {
		if m, err := identity.GetMember(ctx, db, tenant, id); err == nil {
			out = append(out, m.Email)
		}
	}
	return out
}
