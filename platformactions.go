package tenantmanager

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/auth/mail"
	"github.com/metap-org/metap/pkg/kit/errcode"
	"github.com/metap-org/metap/pkg/kit/standard"
	"github.com/metap-org/metap/pkg/query"
	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/platform"
)

// PlatformOps is what the platform actions need of the tenant's database (*platform.Service).
type PlatformOps interface {
	StartSupportSession(
		ctx context.Context,
		tenant, by uuid.UUID,
		byEmail string,
	) (*platform.SupportSession, error)
	RequestOwnerRecovery(
		ctx context.Context,
		tenant, newOwner, by uuid.UUID,
		byEmail, reason string,
	) (*identity.OwnerRecovery, []string, error)
	CompleteOwnerRecovery(ctx context.Context, tenant uuid.UUID) (*identity.OwnerRecovery, error)
	CancelOwnerRecovery(ctx context.Context, tenant, by uuid.UUID) (*identity.OwnerRecovery, error)
}

var _ PlatformOps = (*platform.Service)(nil)

// Directory finds the address of the platform admin who calls (an account of tenant-manager's own database).
type Directory func(ctx context.Context, rc *action.Unit) (string, error)

// Notifier tells a tenant's admins about an owner recovery; nil, or a Mailer that is not configured, sends nothing.
type Notifier struct {
	Mailer *mail.Mailer
}

func (n Notifier) send(ctx context.Context, to []string, msg mail.OwnerRecoveryNotice) {
	if n.Mailer == nil || !n.Mailer.Configured() {
		return
	}
	for _, addr := range to {
		msg.To = addr
		if err := n.Mailer.SendOwnerRecoveryNotice(ctx, msg); err != nil {
			slog.Warn("owner recovery: sending the notice", standard.LogError, err)
		}
	}
}

// PlatformActions are the actions of a tenant that a platform admin runs inside the tenant's database.
// Each refuses a tenant that is not active, but for CancelDeletion, which is for one that waits to be deleted.
type PlatformActions struct {
	Ops       PlatformOps
	Directory Directory
	Notify    Notifier
	// Lifecycle is tenant-manager's own (lifecycle.Service).
	Lifecycle tenancy.WorkspaceLifecycle
	Now       func() time.Time
}

type tenantState struct {
	State string `json:"state"`
}

func (p PlatformActions) active(rec tenantState) error {
	if rec.State != entities.StateActive {
		return action.Conflict(errcode.InvalidTransition, "the tenant is not active")
	}
	return nil
}

func (p PlatformActions) caller(ctx context.Context, a *action.Ctx) (uuid.UUID, string, error) {
	self, err := uuid.Parse(a.RC.UserID)
	if err != nil {
		return uuid.Nil, "", action.NewError(http.StatusForbidden, errcode.Forbidden, "")
	}
	email, err := p.Directory(ctx, a.Unit)
	if err != nil {
		return uuid.Nil, "", err
	}
	return self, email, nil
}

// SupportSessionResult is what startSupportSession answers: the key is shown once.
type SupportSessionResult struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt"`
	Role      string `json:"role"`
	GrantID   string `json:"grantId"`
	MemberID  string `json:"memberId"`
}

// StartSupportSession is tm.tenants.startSupportSession.
func (p PlatformActions) StartSupportSession() action.Action {
	return action.OnRecord(
		entities.Tenants,
		entities.ActionStartSupportSession,
		func(ctx context.Context, a *action.Ctx, rec tenantState, _ action.None) (SupportSessionResult, error) {
			if err := p.active(rec); err != nil {
				return SupportSessionResult{}, err
			}
			self, email, err := p.caller(ctx, a)
			if err != nil {
				return SupportSessionResult{}, err
			}
			s, err := p.Ops.StartSupportSession(ctx, a.ID, self, email)
			if err != nil {
				return SupportSessionResult{}, mapError(err)
			}
			if err := p.ledger(ctx, a, entities.SupportSessions, map[string]any{
				entities.FieldTenantRef: a.ID,
				entities.FieldGrantID:   s.GrantID,
				entities.FieldMemberID:  s.MemberID,
				entities.FieldStartedBy: email,
				entities.FieldRole:      s.Role,
				entities.FieldExpiresAt: s.ExpiresAt.UTC().Format(time.RFC3339),
			}); err != nil {
				return SupportSessionResult{}, err
			}
			a.Audit("startSupportSession", a.ID, map[string]string{"by": email, "role": s.Role})
			return SupportSessionResult{
				Token:     s.Token,
				ExpiresAt: s.ExpiresAt.UTC().Format(time.RFC3339),
				Role:      s.Role,
				GrantID:   s.GrantID.String(),
				MemberID:  s.MemberID.String(),
			}, nil
		},
	)
}

// RecoveryInput is the input of requestOwnerRecovery.
type RecoveryInput struct {
	NewOwnerMember string `json:"newOwnerMember"`
	Reason         string `json:"reason"`
}

// RecoveryResult describes the recovery after an action.
type RecoveryResult struct {
	State       string `json:"state"`
	EffectiveAt string `json:"effectiveAt"`
}

// RequestOwnerRecovery is tm.tenants.requestOwnerRecovery.
func (p PlatformActions) RequestOwnerRecovery() action.Action {
	return action.OnRecord(
		entities.Tenants,
		entities.ActionRequestOwnerRecovery,
		func(ctx context.Context, a *action.Ctx, rec tenantState, in RecoveryInput) (RecoveryResult, error) {
			if err := p.active(rec); err != nil {
				return RecoveryResult{}, err
			}
			newOwner, err := uuid.Parse(in.NewOwnerMember)
			if err != nil {
				return RecoveryResult{}, action.BadRequest("`newOwnerMember` must be a member id")
			}
			self, email, err := p.caller(ctx, a)
			if err != nil {
				return RecoveryResult{}, err
			}
			r, admins, err := p.Ops.RequestOwnerRecovery(
				ctx,
				a.ID,
				newOwner,
				self,
				email,
				in.Reason,
			)
			if err != nil {
				return RecoveryResult{}, mapError(err)
			}
			if err := p.ledger(ctx, a, entities.OwnerRecoveries, map[string]any{
				entities.FieldTenantRef:      a.ID,
				entities.FieldNewOwnerMember: newOwner,
				entities.FieldReason:         in.Reason,
				entities.FieldRequestedBy:    email,
				entities.FieldEffectiveAt:    r.EffectiveAt.UTC().Format(time.RFC3339),
				entities.FieldState:          entities.RecoveryPending,
			}); err != nil {
				return RecoveryResult{}, err
			}
			p.Notify.send(ctx, admins, mail.OwnerRecoveryNotice{
				NewOwner:    newOwner.String(),
				RequestedBy: email,
				Reason:      in.Reason,
				EffectiveAt: r.EffectiveAt,
			})
			a.Audit("requestOwnerRecovery", a.ID, map[string]string{"by": email})
			return RecoveryResult{
				State:       entities.RecoveryPending,
				EffectiveAt: r.EffectiveAt.UTC().Format(time.RFC3339),
			}, nil
		},
	)
}

// CompleteOwnerRecovery is tm.tenants.completeOwnerRecovery.
func (p PlatformActions) CompleteOwnerRecovery() action.Action {
	return action.OnRecord(
		entities.Tenants,
		entities.ActionCompleteOwnerRecovery,
		func(ctx context.Context, a *action.Ctx, rec tenantState, _ action.None) (RecoveryResult, error) {
			if err := p.active(rec); err != nil {
				return RecoveryResult{}, err
			}
			r, err := p.Ops.CompleteOwnerRecovery(ctx, a.ID)
			if err != nil {
				return RecoveryResult{}, mapError(err)
			}
			if err := p.closeLedger(ctx, a, entities.RecoveryCompleted); err != nil {
				return RecoveryResult{}, err
			}
			a.Audit(
				"completeOwnerRecovery",
				a.ID,
				map[string]string{"newOwner": r.NewOwnerMember.String()},
			)
			return RecoveryResult{
				State:       entities.RecoveryCompleted,
				EffectiveAt: r.EffectiveAt.UTC().Format(time.RFC3339),
			}, nil
		},
	)
}

// CancelOwnerRecovery is tm.tenants.cancelOwnerRecovery.
func (p PlatformActions) CancelOwnerRecovery() action.Action {
	return action.OnRecord(
		entities.Tenants,
		entities.ActionCancelOwnerRecovery,
		func(ctx context.Context, a *action.Ctx, rec tenantState, _ action.None) (RecoveryResult, error) {
			self, err := uuid.Parse(a.RC.UserID)
			if err != nil {
				return RecoveryResult{}, action.NewError(
					http.StatusForbidden,
					errcode.Forbidden,
					"",
				)
			}
			r, err := p.Ops.CancelOwnerRecovery(ctx, a.ID, self)
			if err != nil {
				return RecoveryResult{}, mapError(err)
			}
			if err := p.closeLedger(ctx, a, entities.RecoveryCancelled); err != nil {
				return RecoveryResult{}, err
			}
			a.Audit("cancelOwnerRecovery", a.ID, nil)
			return RecoveryResult{
				State:       entities.RecoveryCancelled,
				EffectiveAt: r.EffectiveAt.UTC().Format(time.RFC3339),
			}, nil
		},
	)
}

// CancelDeletionResult is what cancelDeletion answers.
type CancelDeletionResult struct {
	State string `json:"state"`
}

// CancelDeletion is tm.tenants.cancelDeletion.
func (p PlatformActions) CancelDeletion() action.Action {
	return action.OnRecord(
		entities.Tenants,
		entities.ActionCancelDeletion,
		func(ctx context.Context, a *action.Ctx, _ tenantState, _ action.None) (CancelDeletionResult, error) {
			err := p.Lifecycle.CancelDeletion(ctx, a.ID, time.Now())
			if errors.Is(err, tenancy.ErrWrongState) {
				return CancelDeletionResult{}, action.Conflict(
					errcode.InvalidTransition,
					"no deletion of the tenant can be cancelled",
				)
			}
			if err != nil {
				return CancelDeletionResult{}, err
			}
			a.Audit("cancelDeletion", a.ID, nil)
			return CancelDeletionResult{State: entities.StateActive}, nil
		},
	)
}

// Register registers the platform actions.
func (p PlatformActions) Register(reg *action.Registry, deps action.Deps) error {
	for _, act := range []action.Action{p.StartSupportSession(), p.RequestOwnerRecovery(), p.CompleteOwnerRecovery(), p.CancelOwnerRecovery(), p.CancelDeletion()} {
		if err := act.Register(reg, deps); err != nil {
			return err
		}
	}
	return nil
}

func (p PlatformActions) ledger(
	ctx context.Context,
	a *action.Ctx,
	entity string,
	fields map[string]any,
) error {
	data := action.Object{}
	for k, v := range fields {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		data[k] = b
	}
	_, err := a.Records.Create(ctx, entity, data, a.RC, nil)
	return err
}

// closeLedger marks the tenant's pending recovery row completed or cancelled.
func (p PlatformActions) closeLedger(ctx context.Context, a *action.Ctx, state string) error {
	tenant, _ := json.Marshal(a.ID)
	_ = tenant
	res, err := a.Records.List(ctx, entities.OwnerRecoveries, query.ListInput{
		Limit: 50,
		Filters: [][2]string{
			{
				entities.FieldTenantRef,
				a.ID.String(),
			},
			{entities.FieldState, entities.RecoveryPending},
		},
	}, a.RC)
	if err != nil {
		return err
	}
	st, _ := json.Marshal(state)
	for _, row := range res.Data {
		if string(row.Data[entities.FieldState]) != `"`+entities.RecoveryPending+`"` {
			continue
		}
		if _, err := a.Records.Update(
			ctx,
			entities.OwnerRecoveries,
			row.ID,
			row.Version,
			action.Object{entities.FieldState: st},
			a.RC,
			nil,
		); err != nil {
			return err
		}
	}
	return nil
}

// mapError turns the failures of the tenant's database into the platform's envelope.
func mapError(err error) error {
	switch {
	case errors.Is(err, identity.ErrSupportGrantInactive):
		return action.Conflict(errcode.Forbidden, "the tenant has no active support grant")
	case errors.Is(err, identity.ErrRecoveryPending):
		return action.Conflict(errcode.InvalidTransition, err.Error())
	case errors.Is(err, identity.ErrRecoveryNotReady):
		return action.Conflict(errcode.InvalidTransition, err.Error())
	case errors.Is(err, identity.ErrNoRecovery), errors.Is(err, identity.ErrNotFound):
		return action.NewError(http.StatusNotFound, errcode.NotFound, err.Error())
	case errors.Is(err, identity.ErrSupportReason):
		return action.BadRequest(err.Error())
	}
	return err
}
