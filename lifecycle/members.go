package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/kit/errcode"
	"github.com/metap-org/metap/pkg/kit/httpx"
	"github.com/metap-org/metap/pkg/kit/httpx/router"
	"github.com/metap-org/metap/pkg/tenancy"

	"github.com/metap-org/tenant-manager/entities"
)

var (
	_ tenancy.MemberDirectory = (*Service)(nil)
	_ tenancy.MemberDirectory = (*Client)(nil)
)

// Workspace is one line of the list of workspaces of a person.
type Workspace struct {
	TenantID uuid.UUID `json:"tenantId"`
	Name     string    `json:"name"`
	// Hostname is where it answers, "" for none.
	Hostname string `json:"hostname"`
	// State is "active" or "invited", of the person there.
	State string `json:"state"`
}

// NewWorkspace is a workspace that a signed-in person asks for. Email is proven.
type NewWorkspace struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Name        string `json:"name"`
	Address     string `json:"address"`
}

// Maker makes a workspace with its database and its first admin (signup.Service).
type Maker interface {
	Make(ctx context.Context, in NewWorkspace) (*Workspace, error)
}

// ReportMembers keeps who the members of tenant were at time at, unless a later report is there already.
func (s *Service) ReportMembers(
	ctx context.Context,
	tenant uuid.UUID,
	at time.Time,
	people map[string]string,
) error {
	emails, states := make([]string, 0, len(people)), make([]string, 0, len(people))
	for email, state := range people {
		emails, states = append(emails, strings.ToLower(email)), append(states, state)
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// Two reports of one workspace take turns at this row.
		tag, err := tx.Exec(
			ctx,
			`INSERT INTO "tm"."tm_membership_reports" AS r (tenant_id, reported_at)
			VALUES ($1, $2)
			ON CONFLICT (tenant_id) DO UPDATE SET reported_at = EXCLUDED.reported_at
			WHERE r.reported_at < EXCLUDED.reported_at`,
			tenant,
			at,
		)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM "tm"."tm_memberships"
			WHERE tenant_id = $1 AND email <> ALL($2)`, tenant, emails); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO "tm"."tm_memberships" AS m (tenant_id, email, state)
			SELECT $1, email, state FROM unnest($2::text[], $3::text[]) AS p (email, state)
			ON CONFLICT (tenant_id, email) DO UPDATE SET state = EXCLUDED.state
			WHERE m.state <> EXCLUDED.state`, tenant, emails, states)
		return err
	})
}

// WorkspacesOf are the open workspaces of the person with that address, by name.
func (s *Service) WorkspacesOf(ctx context.Context, email string) ([]Workspace, error) {
	rows, err := s.Pool.Query(ctx, fmt.Sprintf(`SELECT t.id, t.%q, coalesce(t.%q, ''), m.state
		FROM "tm"."tm_memberships" m JOIN %s t ON t.id = m.tenant_id
		WHERE m.email = lower($1) AND t.deleted = false AND t.%q = $2
		ORDER BY t.%q, t.id LIMIT 500`,
		entities.FieldName, entities.FieldHostname, entities.TableName, entities.FieldState,
		entities.FieldName), email, entities.StateActive)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Workspace])
}

func (s *Service) members(mux *router.Router) {
	mux.HandleFunc("PUT "+PathMembers, func(w http.ResponseWriter, r *http.Request) {
		id, ok := tenantID(w, r)
		if !ok {
			return
		}
		var body membersReport
		if !httpx.DecodeJSONOrFail(w, r, &body) {
			return
		}
		if body.At.IsZero() || body.At.After(time.Now().Add(time.Hour)) {
			httpx.WriteError(
				w,
				http.StatusBadRequest,
				errcode.ValidationFailed,
				"at must be a time that has been",
			)
			return
		}
		finish(w, s.ReportMembers(r.Context(), id, body.At, body.People))
	})
	mux.HandleFunc("GET "+PathWorkspaces, func(w http.ResponseWriter, r *http.Request) {
		all, err := s.WorkspacesOf(r.Context(), r.URL.Query().Get("email"))
		if err != nil {
			finish(w, err)
			return
		}
		if all == nil {
			all = []Workspace{}
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": all})
	})
	mux.HandleFunc("POST "+PathWorkspaces, func(w http.ResponseWriter, r *http.Request) {
		if s.Maker == nil {
			httpx.WriteError(
				w,
				http.StatusNotImplemented,
				errcode.NotSupported,
				"no workspaces are made here",
			)
			return
		}
		var body NewWorkspace
		if !httpx.DecodeJSONOrFail(w, r, &body) {
			return
		}
		made, err := s.Maker.Make(r.Context(), body)
		if refused, ok := errors.AsType[*action.Error](err); ok {
			httpx.WriteError(w, int(refused.Status), refused.Code, refused.Message)
			return
		}
		if err != nil {
			finish(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{"data": made})
	})
}

type membersReport struct {
	At     time.Time         `json:"at"`
	People map[string]string `json:"people"`
}

func (c *Client) ReportMembers(
	ctx context.Context,
	tenant uuid.UUID,
	at time.Time,
	people map[string]string,
) error {
	status, _, err := c.do(ctx, http.MethodPut, "/tenants/"+tenant.String()+"/members",
		membersReport{At: at, People: people})
	return result(status, err)
}

// WorkspacesOf are the open workspaces of the person with that address.
func (c *Client) WorkspacesOf(ctx context.Context, email string) ([]Workspace, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/workspaces?email="+url.QueryEscape(email), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data []Workspace `json:"data"`
	}
	return out.Data, answer(status, raw, &out)
}

// Make makes a workspace. A refusal, such as an address that is taken, is an *action.Error to pass on.
func (c *Client) Make(ctx context.Context, in NewWorkspace) (*Workspace, error) {
	slow := *c
	if c.HTTP == nil {
		// A new database gets all the migrations.
		slow.HTTP = &http.Client{Timeout: time.Minute}
	}
	status, raw, err := slow.do(ctx, http.MethodPost, "/workspaces", in)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data Workspace `json:"data"`
	}
	if err := answer(status, raw, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// answer reads a good answer into out, and makes an error of any other.
func answer(status int, raw []byte, out any) error {
	if status >= 200 && status < 300 {
		return json.Unmarshal(raw, out)
	}
	var refused struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if status >= 400 && status < 500 && status != http.StatusUnauthorized &&
		json.Unmarshal(raw, &refused) == nil && refused.Error.Code != "" {
		return action.NewError(uint16(status), refused.Error.Code, refused.Error.Message)
	}
	return fmt.Errorf("tenant-manager answered %d", status)
}
