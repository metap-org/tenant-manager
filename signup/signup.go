// Package signup is self-service registration in a tenant-per-database world: a person asks for a
// workspace, confirms the emailed link, and then gets a tenant row, a database of its own, and the first
// admin account inside that database. The pending request lives in tenant-manager's database (nothing of
// the person exists in any tenant until they confirm).
package signup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/auth/mail"
	"github.com/metap-org/metap/pkg/kit/standard"
	"github.com/metap-org/metap/pkg/permission"
	"github.com/metap-org/metap/pkg/permission/rolestore"

	"github.com/metap-org/tenant-manager/entities"
)

// ErrNameTaken: another tenant has this name.
var ErrNameTaken = errors.New("a workspace with this name already exists")

// ErrInvalidName: the workspace name is empty or too long.
var ErrInvalidName = errors.New("a workspace name of 1-200 characters is required")

// Provisioning creates and migrates a tenant's database (*provision.Provisioner).
type Provisioning interface {
	Provision(ctx context.Context, id uuid.UUID) (string, error)
}

// Service registers tenants from confirmed signups.
type Service struct {
	// Pool is tenant-manager's own database (pending signups, tenant rows).
	Pool *pgxpool.Pool
	// Provisioner creates the tenant's database.
	Provisioner Provisioning
	// TenantPool is the pool of a tenant's database (tenancy.Router.PoolFor).
	TenantPool func(ctx context.Context, tenant uuid.UUID) (*pgxpool.Pool, error)
	// Mailer sends the confirmation; nil sends nothing (the link is only logged at debug level).
	Mailer *mail.Mailer
	Now    func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Request records a pending signup and mails the link. It never says whether the address is known: an
// address that asked too often gets no mail and the same answer.
func (s *Service) Request(ctx context.Context, email, password, tenantName, displayName string) error {
	tenantName = strings.TrimSpace(tenantName)
	if tenantName == "" || len(tenantName) > 200 {
		return ErrInvalidName
	}
	if err := identity.ValidatePasswordLength(password, identity.MinPasswordLength); err != nil {
		return err
	}
	now := s.now()
	token, err := identity.CreateSignup(ctx, s.Pool, email, tenantName, displayName, password, now)
	if err != nil || token == "" {
		return err
	}
	slog.Debug("signup verification link (debug log only)", "token", token)
	if s.Mailer == nil || !s.Mailer.Configured() {
		return nil
	}
	to, _ := identity.NormalizeEmail(email)
	if err := s.Mailer.SendSignupVerification(ctx, mail.SignupVerification{To: to, TenantName: tenantName,
		Link: s.Mailer.Link("/signup/verify", token), ExpiresAt: now.Add(identity.SignupTTL)}); err != nil {
		slog.Error("signup: sending the confirmation", standard.LogError, err)
	}
	return nil
}

// Registered is the outcome of a confirmed signup.
type Registered struct {
	TenantID uuid.UUID
	Database string
	MemberID uuid.UUID
	Email    string
}

// Verify consumes the link and builds the workspace. When any step fails the tenant row is marked deleted
// (its name is free again) and the link is put back, so the person can try again; a database created
// meanwhile is left for an operator to drop (this code never drops one).
func (s *Service) Verify(ctx context.Context, token string) (*Registered, error) {
	su, err := identity.ConsumeSignup(ctx, s.Pool, token, s.now())
	if err != nil {
		return nil, err
	}
	out, err := s.build(ctx, su)
	if err != nil {
		if rerr := identity.RestoreSignup(context.WithoutCancel(ctx), s.Pool, su); rerr != nil {
			slog.Error("signup: putting the link back", standard.LogError, rerr)
		}
		return nil, err
	}
	return out, nil
}

func (s *Service) build(ctx context.Context, su *identity.Signup) (*Registered, error) {
	id := uuid.New()
	if err := s.insertTenant(ctx, id, su.TenantName); err != nil {
		return nil, err
	}
	fail := func(cause error) (*Registered, error) {
		if _, err := s.Pool.Exec(context.WithoutCancel(ctx), fmt.Sprintf(`UPDATE %s SET state = $2, deleted = true WHERE id = $1`, entities.TableName),
			id, entities.StateDeleted); err != nil {
			slog.Error("signup: marking the tenant deleted", standard.LogError, err)
		}
		return nil, cause
	}
	database, err := s.Provisioner.Provision(ctx, id)
	if err != nil {
		return fail(err)
	}
	// The router only serves an active tenant, so the tenant is activated before its first account is made;
	// a failure from here on marks it deleted again.
	if _, err := s.Pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET state = $2 WHERE id = $1`, entities.TableName), id, entities.StateActive); err != nil {
		return fail(err)
	}
	pool, err := s.TenantPool(ctx, id)
	if err != nil {
		return fail(err)
	}
	m, err := s.firstAdmin(ctx, pool, id, su)
	if err != nil {
		return fail(err)
	}
	return &Registered{TenantID: id, Database: database, MemberID: m.ID, Email: m.Email}, nil
}

// firstAdmin creates the person's account in the tenant's own database with the admin role and makes them
// the owner, all or nothing.
func (s *Service) firstAdmin(ctx context.Context, pool *pgxpool.Pool, tenant uuid.UUID, su *identity.Signup) (*identity.Member, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	m, _, err := identity.AddMember(ctx, tx, identity.NewMember{TenantID: tenant, Email: su.Email,
		DisplayName: su.DisplayName, PasswordHash: su.PasswordHash})
	if err != nil {
		return nil, err
	}
	if err := rolestore.EnsureBuiltinRoles(ctx, tx, tenant); err != nil {
		return nil, err
	}
	if err := rolestore.AssignRole(ctx, tx, tenant, m.ID, permission.RoleAdmin, nil); err != nil {
		return nil, err
	}
	if err := identity.SetOwner(ctx, tx, tenant, m.ID); err != nil {
		return nil, err
	}
	return m, tx.Commit(ctx)
}

func (s *Service) insertTenant(ctx context.Context, id uuid.UUID, name string) error {
	_, err := s.Pool.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (id, tenant_id, name, state) VALUES ($1, $2, $3, $4)`, entities.TableName),
		id, uuid.Nil, name, entities.StateProvisioning)
	var pe interface{ SQLState() string }
	if errors.As(err, &pe) && pe.SQLState() == "23505" {
		return ErrNameTaken
	}
	return err
}
