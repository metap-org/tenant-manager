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
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/auth/mail"
	"github.com/metap-org/metap/pkg/auth/workspace"
	"github.com/metap-org/metap/pkg/kit/standard"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/lifecycle"
)

// ErrNameTaken: another tenant has this name.
var ErrNameTaken = errors.New("a workspace with this name already exists")

// ErrTooMany: this person made MaxMadePerDay workspaces in the last 24 hours.
var ErrTooMany = errors.New("too many new workspaces today")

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
	// BaseDomain is the domain the workspaces' addresses are under ("app.example.com": the workspace acme
	// answers on acme.app.example.com). Empty gives a workspace no hostname at signup.
	BaseDomain string
	Now        func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Request records a pending signup and mails the link. It never says whether the email is known: one that
// asked too often gets no mail and the same answer. A workspace address already in use is refused here, as
// anyone can see that by opening it.
func (s *Service) Request(ctx context.Context, reg Registration) error {
	tenantName := strings.TrimSpace(reg.TenantName)
	if tenantName == "" || len(tenantName) > 200 {
		return ErrInvalidName
	}
	host, err := hostname(reg.Address, s.BaseDomain)
	if err != nil {
		return err
	}
	if err := identity.ValidatePasswordLength(
		reg.Password,
		identity.MinPasswordLength,
	); err != nil {
		return err
	}
	if host != "" {
		var taken bool
		if err := s.Pool.QueryRow(ctx, fmt.Sprintf(
			`SELECT EXISTS (SELECT 1 FROM %s WHERE %q = $1 AND deleted = false)`,
			entities.TableName, entities.FieldHostname,
		), host).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrAddressTaken
		}
	}
	now := s.now()
	token, err := Create(ctx, s.Pool, reg, host, now)
	if err != nil || token == "" {
		return err
	}
	slog.Debug("signup verification link (debug log only)", "token", token)
	if s.Mailer == nil || !s.Mailer.Configured() {
		return nil
	}
	to, _ := identity.NormalizeEmail(reg.Email)
	if err := s.Mailer.SendSignupVerification(ctx, mail.SignupVerification{
		To:         to,
		TenantName: tenantName,
		Link:       s.Mailer.Link("/signup/verify", token),
		ExpiresAt:  now.Add(TTL),
	}); err != nil {
		slog.Error("signup: sending the confirmation", standard.LogError, err)
	}
	return nil
}

// MaxMadePerDay is how many workspaces a person makes in 24 hours.
const MaxMadePerDay = 5

// Make makes a workspace for somebody who is signed in, so their address is proven. They have no password in it: they
// come in through the accounts service.
func (s *Service) Make(
	ctx context.Context,
	in lifecycle.NewWorkspace,
) (*lifecycle.Workspace, error) {
	email, err := identity.NormalizeEmail(in.Email)
	if err != nil {
		return nil, Refusal(err)
	}
	email = strings.ToLower(email) // it is what counts and locks go by
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 200 {
		return nil, Refusal(ErrInvalidName)
	}
	host, err := hostname(in.Address, s.BaseDomain)
	if err != nil {
		return nil, Refusal(err)
	}
	id := uuid.New()
	if err := s.countMade(ctx, id, email); err != nil {
		return nil, Refusal(err)
	}
	made, err := s.buildAs(ctx, id, &Pending{
		Email:       email,
		TenantName:  name,
		DisplayName: strings.TrimSpace(in.DisplayName),
		Hostname:    host,
	})
	if err != nil {
		if _, uncounted := s.Pool.Exec(context.WithoutCancel(ctx),
			`DELETE FROM "tm"."tm_workspace_makers" WHERE tenant_id = $1`, id); uncounted != nil {
			slog.Error("signup: a workspace that was not made counts", standard.LogError, uncounted)
		}
		return nil, Refusal(err)
	}
	return &lifecycle.Workspace{
		TenantID: made.TenantID,
		Name:     name,
		Hostname: host,
		State:    identity.StatusActive,
	}, nil
}

// countMade notes that email makes tenant, or refuses. Two requests of one person take turns.
func (s *Service) countMade(ctx context.Context, tenant uuid.UUID, email string) error {
	now := s.now()
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('tm.make ' || $1, 0))`,
			email,
		); err != nil {
			return err
		}
		var made int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM "tm"."tm_workspace_makers"
			WHERE email = $1 AND created_at > $2`, email, now.Add(-24*time.Hour)).Scan(&made); err != nil {
			return err
		}
		if made >= MaxMadePerDay {
			return ErrTooMany
		}
		_, err := tx.Exec(
			ctx,
			`INSERT INTO "tm"."tm_workspace_makers" (tenant_id, email, created_at)
			VALUES ($1, $2, $3)`,
			tenant,
			email,
			now,
		)
		return err
	})
}

// index puts the first admin into the list of members, before the workspace has reported any.
func (s *Service) index(ctx context.Context, pool *pgxpool.Pool, tenant uuid.UUID, email string) {
	var at time.Time
	err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at)
	if err == nil {
		err = (&lifecycle.Service{Pool: s.Pool}).ReportMembers(ctx, tenant, at,
			map[string]string{email: identity.StatusActive})
	}
	if err != nil {
		// The workspace is there, and reports its members itself later.
		slog.ErrorContext(
			ctx,
			"signup: listing the workspace for its owner",
			standard.LogError,
			err,
		)
	}
}

// Refusal is err as a caller of the API reads it. An error of the service itself stays what it is.
func Refusal(err error) error {
	switch {
	case errors.Is(err, ErrNameTaken):
		return action.Conflict(CodeNameTaken, err.Error())
	case errors.Is(err, ErrAddressTaken):
		return action.Conflict(CodeAddressTaken, err.Error())
	case errors.Is(err, ErrTooMany):
		return action.NewError(http.StatusTooManyRequests, CodeTooMany, err.Error())
	case errors.Is(err, ErrInvalidAddress):
		return action.NewError(http.StatusBadRequest, CodeAddressInvalid, err.Error())
	case errors.Is(err, ErrInvalidName),
		errors.Is(err, ErrNoAddresses),
		errors.Is(err, identity.ErrInvalidEmail):
		return action.BadRequest(err.Error())
	}
	return err
}

// Codes of the refusals of Make.
const (
	CodeNameTaken      = "workspace_name_taken"
	CodeAddressTaken   = "workspace_address_taken"
	CodeAddressInvalid = "workspace_address_invalid"
	CodeTooMany        = "too_many_workspaces"
)

// Registered is the outcome of a confirmed signup.
type Registered struct {
	TenantID uuid.UUID
	Database string
	MemberID uuid.UUID
	Email    string
	// Hostname is where the workspace answers, "" for none.
	Hostname string
}

// Verify consumes the link and builds the workspace. When any step fails the tenant row is marked deleted
// (its name is free again) and the link is put back, so the person can try again; a database created
// meanwhile is not dropped here; the deleted-tenant sweep (lifecycle.Service.DropExpired, opt-in) does it.
func (s *Service) Verify(ctx context.Context, token string) (*Registered, error) {
	su, err := consume(ctx, s.Pool, token, s.now())
	if err != nil {
		return nil, err
	}
	out, err := s.build(ctx, su)
	if err != nil {
		if rerr := restore(context.WithoutCancel(ctx), s.Pool, su); rerr != nil {
			slog.Error("signup: putting the link back", standard.LogError, rerr)
		}
		return nil, err
	}
	return out, nil
}

func (s *Service) build(ctx context.Context, su *Pending) (*Registered, error) {
	return s.buildAs(ctx, uuid.New(), su)
}

func (s *Service) buildAs(ctx context.Context, id uuid.UUID, su *Pending) (*Registered, error) {
	if err := s.insertTenant(ctx, id, su.TenantName, su.Hostname); err != nil {
		return nil, err
	}
	fail := func(cause error) (*Registered, error) {
		if _, err := s.Pool.Exec(
			context.WithoutCancel(ctx),
			fmt.Sprintf(
				`UPDATE %s SET state = $2, deleted = true WHERE id = $1`,
				entities.TableName,
			),
			id,
			entities.StateDeleted,
		); err != nil {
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
	if _, err := s.Pool.Exec(
		ctx,
		fmt.Sprintf(`UPDATE %s SET state = $2 WHERE id = $1`, entities.TableName),
		id,
		entities.StateActive,
	); err != nil {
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
	s.index(ctx, pool, id, m.Email)
	return &Registered{
		TenantID: id,
		Database: database,
		MemberID: m.ID,
		Email:    m.Email,
		Hostname: su.Hostname,
	}, nil
}

// firstAdmin creates the person's account in the tenant's own database with the admin role and makes them
// the owner, all or nothing (metap's workspace.CreateFirstAdmin is the one definition of those steps).
func (s *Service) firstAdmin(
	ctx context.Context,
	pool *pgxpool.Pool,
	tenant uuid.UUID,
	su *Pending,
) (*identity.Member, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	m, err := workspace.CreateFirstAdmin(ctx, tx, tenant, identity.NewMember{
		Email:        su.Email,
		DisplayName:  su.DisplayName,
		PasswordHash: su.PasswordHash,
	})
	if err != nil {
		return nil, err
	}
	return m, tx.Commit(ctx)
}

func (s *Service) insertTenant(ctx context.Context, id uuid.UUID, name, hostname string) error {
	_, err := s.Pool.Exec(
		ctx,
		fmt.Sprintf(
			`INSERT INTO %s (id, name, state, %q) VALUES ($1, $2, $3, $4)`,
			entities.TableName, entities.FieldHostname,
		),
		id,
		name,
		entities.StateProvisioning,
		orNull(hostname),
	)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		if pe.ConstraintName == "uniq_tm_tenants_hostname" {
			return ErrAddressTaken
		}
		return ErrNameTaken
	}
	return err
}
