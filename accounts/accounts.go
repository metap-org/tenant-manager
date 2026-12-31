// Package accounts is the service where the people of a deployment sign in, before they choose a workspace. It has a
// database of its own with one account for each person: password, second factor, passkeys and Google are metap's, as is
// telling the workspaces who somebody is (app.Options.AccountsFor). What is here is signing up, the list of the
// workspaces of a person, and making one.
//
// It is not tenant-manager itself, as the accounts there are those of the people who run the platform.
package accounts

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

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/kit/errcode"
	"github.com/metap-org/metap/pkg/kit/httpx"
	"github.com/metap-org/metap/pkg/kit/standard"
	"github.com/metap-org/metap/pkg/tenancy/remember"
	"github.com/metap-org/metap/pkg/tenancy/tenantctx"
	"github.com/metap-org/metap/pkg/web"
	"github.com/metap-org/metap/pkg/web/middleware"

	"github.com/metap-org/tenant-manager/lifecycle"
)

// Tenant is the one tenant id the sessions of the accounts service carry.
var Tenant = uuid.MustParse("6a1c0f2e-4b7d-4f38-9a55-acc0a2700001")

// mailsPerHour is how many mails one address gets for signing up.
const mailsPerHour = 3

// Workspaces is tenant-manager (*lifecycle.Client).
type Workspaces interface {
	WorkspacesOf(ctx context.Context, email string) ([]lifecycle.Workspace, error)
	Make(ctx context.Context, in lifecycle.NewWorkspace) (*lifecycle.Workspace, error)
	TenantForHostname(ctx context.Context, host string) (uuid.UUID, bool, error)
}

// Service is what the routes need.
type Service struct {
	Workspaces Workspaces
	// ProductName is in the mails.
	ProductName string
	Now         func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// IsWorkspace says whether host is an address of a workspace, for app.Options.AccountsFor. It goes on with what it knew for
// an hour when tenant-manager is away, so people can still open workspaces.
func IsWorkspace(all Workspaces) func(ctx context.Context, host string) (bool, error) {
	known := &remember.Answers[bool]{
		TTL:     time.Minute,
		Stale:   time.Hour,
		Keep:    func(found bool) bool { return found },
		Timeout: 3 * time.Second,
		Max:     4096,
	}
	return func(ctx context.Context, host string) (bool, error) {
		return known.Get(ctx, host, func(ctx context.Context) (bool, error) {
			_, found, err := all.TenantForHostname(ctx, host)
			return found, err
		})
	}
}

// Routes are the routes of the accounts service beside metap's own.
//
//	POST /auth/signup    {email}           202, the same for an address that has an account
//	GET  /me/account                       200 {email, name, providers}
//	GET  /me/workspaces                    200 [{tenantId, name, url, state}], state "active" or "invited"
//	POST /me/workspaces  {name, address}   201 {tenantId, name, url, state}
func (s *Service) Routes(r *web.Router, state *web.State) {
	guard := middleware.RateLimitBehind(6*time.Second, 10, state.TrustedProxies)
	web.Public(r, state).
		Group(guard).
		Post("/auth/signup", func(w http.ResponseWriter, req *http.Request) {
			s.signUp(w, req, state)
		})
	own := web.Authenticated(r, state)
	own.Get(
		"/me/account",
		func(w http.ResponseWriter, req *http.Request) { s.account(w, req, state) },
	)
	own.Get(
		"/me/workspaces",
		func(w http.ResponseWriter, req *http.Request) { s.list(w, req, state) },
	)
	own.Post(
		"/me/workspaces",
		func(w http.ResponseWriter, req *http.Request) { s.make(w, req, state) },
	)
}

func (s *Service) signUp(w http.ResponseWriter, r *http.Request, state *web.State) {
	var body struct {
		Email string `json:"email"`
	}
	if !web.DecodeJSONBody(w, r, &body) {
		return
	}
	email, err := identity.NormalizeEmail(body.Email)
	if err != nil {
		web.Error(w, action.BadRequest(err.Error()))
		return
	}
	// Neither the answer nor how long it takes says whether there is an account.
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
		defer cancel()
		if err := s.SignUp(ctx, state, strings.ToLower(email)); err != nil {
			slog.ErrorContext(ctx, "accounts: signing up", standard.LogError, err)
		}
	}()
	httpx.WriteJSON(
		w,
		http.StatusAccepted,
		map[string]any{"data": map[string]bool{"accepted": true}},
	)
}

// SignUp mails a link that opens an account for email, in lower case. Whoever has an account gets a
// mail that says so.
func (s *Service) SignUp(ctx context.Context, state *web.State, email string) error {
	now := s.now()
	token, exists, err := s.invite(ctx, state, email, now)
	if err != nil {
		return err
	}
	if exists {
		return state.Mailer.Send(
			ctx,
			email,
			"You already have a "+s.ProductName+" account",
			fmt.Sprintf(
				"Somebody asked for a new %s account with this address, and there is one already.\n\n"+
					"Sign in: %s/login\nForgot the password: %[2]s/forgot-password\n\n"+
					"If it was not you, there is nothing to do.\n",
				s.ProductName,
				strings.TrimRight(state.PublicAppURL, "/"),
			),
		)
	}
	if token == "" {
		slog.WarnContext(ctx, "accounts: the hourly limit of mails for signing up is reached")
		return nil
	}
	return state.Mailer.Send(ctx, email, "Finish your "+s.ProductName+" account", fmt.Sprintf(
		"Open this link to choose your name and password:\n\n%s\n\n"+
			"It works once, until %s.\n\nIf you did not ask for this, there is nothing to do.\n",
		state.Mailer.Link("/signup/verify", token),
		now.Add(identity.InvitationTTL).UTC().Format("2006-01-02 15:04 UTC")))
}

// invite makes the account wait for its owner, as an invitation does. token is "" when email got enough mails.
func (s *Service) invite(
	ctx context.Context,
	state *web.State,
	email string,
	now time.Time,
) (token string, exists bool, err error) {
	err = pgx.BeginFunc(ctx, state.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('accounts.signup ' || $1, 0))`,
			email,
		); err != nil {
			return err
		}
		m, err := identity.MemberByEmail(ctx, tx, Tenant, email)
		if errors.Is(err, identity.ErrNotFound) {
			m, _, err = identity.AddMember(ctx, tx,
				identity.NewMember{TenantID: Tenant, Email: email, Status: identity.StatusInvited})
		}
		if err != nil {
			return err
		}
		if m.Status != identity.StatusInvited {
			exists = true
			return nil
		}
		var mails int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM meta_invitations
			WHERE member_id = $1 AND created_at > $2`, m.ID, now.Add(-time.Hour)).Scan(&mails); err != nil {
			return err
		}
		if mails >= mailsPerHour {
			return nil
		}
		token, _, err = identity.CreateInvitation(ctx, tx,
			identity.NewInvitation{TenantID: Tenant, MemberID: m.ID, AccountID: m.AccountID}, now)
		return err
	})
	return token, exists, err
}

// person is who is signed in.
func person(r *http.Request, state *web.State) (*identity.Member, error) {
	rc := web.RC(r)
	id, err := uuid.Parse(rc.UserID)
	if err != nil {
		return nil, err
	}
	m, err := identity.GetMember(r.Context(), state.Pool, Tenant, id)
	if err == nil && m.AuthProvider == identity.ServiceAccountProvider {
		err = action.NewError(http.StatusForbidden, errcode.Forbidden, "This is for people.")
	}
	return m, err
}

func (s *Service) account(w http.ResponseWriter, r *http.Request, state *web.State) {
	m, err := person(r, state)
	if err != nil {
		web.Error(w, err)
		return
	}
	providers, err := identity.ProvidersOf(r.Context(), state.Pool, m.ID)
	if err != nil {
		web.Error(w, err)
		return
	}
	if providers == nil {
		providers = []string{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"email": m.Email, "name": m.DisplayName, "providers": providers,
	}})
}

type workspaceJSON struct {
	TenantID uuid.UUID `json:"tenantId"`
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	State    string    `json:"state"`
}

func asJSON(state *web.State, w lifecycle.Workspace) workspaceJSON {
	return workspaceJSON{
		TenantID: w.TenantID,
		Name:     w.Name,
		URL:      tenantctx.OriginAt(state.PublicAppURL, w.Hostname),
		State:    w.State,
	}
}

func (s *Service) list(w http.ResponseWriter, r *http.Request, state *web.State) {
	m, err := person(r, state)
	if err != nil {
		web.Error(w, err)
		return
	}
	all, err := s.Workspaces.WorkspacesOf(r.Context(), m.Email)
	if err != nil {
		away(w, r, err)
		return
	}
	out := []workspaceJSON{}
	for _, one := range all {
		if one.Hostname != "" {
			out = append(out, asJSON(state, one))
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Service) make(w http.ResponseWriter, r *http.Request, state *web.State) {
	var body struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	}
	if !web.DecodeJSONBody(w, r, &body) {
		return
	}
	m, err := person(r, state)
	if err != nil {
		web.Error(w, err)
		return
	}
	// Goes on when the browser leaves, or the person would find half a workspace.
	made, err := s.Workspaces.Make(context.WithoutCancel(r.Context()), lifecycle.NewWorkspace{
		Email:       m.Email,
		DisplayName: m.DisplayName,
		Name:        body.Name,
		Address:     body.Address,
	})
	if _, refused := errors.AsType[*action.Error](err); refused {
		web.Error(w, err)
		return
	}
	if err != nil {
		away(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"data": asJSON(state, *made)})
}

func away(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "accounts: asking tenant-manager", standard.LogError, err)
	web.Error(w, action.NewError(http.StatusServiceUnavailable, "workspaces_unavailable",
		"The workspaces cannot be reached right now. Try again in a moment."))
}
