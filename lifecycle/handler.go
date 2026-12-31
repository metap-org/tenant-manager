package lifecycle

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/metap-org/metap/pkg/kit/errcode"
	"github.com/metap-org/metap/pkg/kit/httpx"
	"github.com/metap-org/metap/pkg/kit/httpx/router"
)

// Paths, relative to where Handler is mounted (tenant-manager mounts it at /lifecycle).
const (
	PathTenant       = "/tenants/{id}"
	PathDeletion     = "/tenants/{id}/deletion"
	PathCancel       = "/tenants/{id}/deletion/cancel"
	PathHostname     = "/hostnames/{host}"
	PathMembers      = "/tenants/{id}/members"
	PathWorkspaces   = "/workspaces"
	maxRetentionSecs = 366 * 24 * 3600
)

// Handler serves a Service to the product services that share secret with tenant-manager:
//
//	GET  /tenants/{id}                 200 {"data":{"name":...}}
//	POST /tenants/{id}/deletion        {"retentionSeconds":n}   204; 409 when no deletion can be scheduled
//	POST /tenants/{id}/deletion/cancel 204; 409 when there is none to cancel
//	GET  /hostnames/{host}             200 {"data":{"tenantId":...}}; 404 when no active tenant answers
//	PUT  /tenants/{id}/members         {"at":time,"people":{email:state}} 204; an older report changes nothing
//	GET  /workspaces?email=            200 {"data":[{tenantId,name,hostname,state}]}, the open workspaces of a person
//	POST /workspaces                   {email,displayName,name,address} 201 {"data":{...}}; email has to be proven
//
// Every request needs "Authorization: Bearer <secret>". The secret is the operator's own trust between
// their backend services (the same services already hold access to every tenant's database); a tenant's
// admin never sees it. An empty secret serves nothing: refusing is the safe default.
func Handler(s *Service, secret string) http.Handler {
	mux := router.New()
	mux.HandleFunc("GET "+PathTenant, func(w http.ResponseWriter, r *http.Request) {
		id, ok := tenantID(w, r)
		if !ok {
			return
		}
		httpx.WriteJSON(
			w,
			http.StatusOK,
			map[string]any{"data": map[string]string{"name": s.Name(r.Context(), id)}},
		)
	})
	mux.HandleFunc("POST "+PathDeletion, func(w http.ResponseWriter, r *http.Request) {
		id, ok := tenantID(w, r)
		if !ok {
			return
		}
		var body struct {
			RetentionSeconds int64 `json:"retentionSeconds"`
		}
		if !httpx.DecodeJSONOrFail(w, r, &body) {
			return
		}
		if body.RetentionSeconds <= 0 || body.RetentionSeconds > maxRetentionSecs {
			httpx.WriteError(
				w,
				http.StatusBadRequest,
				errcode.ValidationFailed,
				"retentionSeconds must be between 1 and 366 days",
			)
			return
		}
		finish(
			w,
			s.RequestDeletion(
				r.Context(),
				id,
				time.Now(),
				time.Duration(body.RetentionSeconds)*time.Second,
			),
		)
	})
	mux.HandleFunc("POST "+PathCancel, func(w http.ResponseWriter, r *http.Request) {
		id, ok := tenantID(w, r)
		if !ok {
			return
		}
		finish(w, s.CancelDeletion(r.Context(), id, time.Now()))
	})
	mux.HandleFunc("GET "+PathHostname, func(w http.ResponseWriter, r *http.Request) {
		id, found, err := s.TenantForHostname(r.Context(), r.PathValue("host"))
		if err != nil {
			httpx.WriteError(
				w,
				http.StatusInternalServerError,
				errcode.InternalError,
				"lookup failed",
			)
			return
		}
		if !found {
			httpx.WriteError(w, http.StatusNotFound, errcode.NotFound, "no such hostname")
			return
		}
		httpx.WriteJSON(
			w,
			http.StatusOK,
			map[string]any{"data": map[string]string{"tenantId": id.String()}},
		)
	})
	s.members(mux)
	return authenticated(secret, mux)
}

func authenticated(secret string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := httpx.BearerToken(r.Header.Get("Authorization"))
		if secret == "" || !ok || !httpx.SecretEqual(token, secret) {
			httpx.WriteError(
				w,
				http.StatusUnauthorized,
				errcode.Unauthorized,
				"a lifecycle secret is required",
			)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func tenantID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		httpx.WriteError(
			w,
			http.StatusBadRequest,
			errcode.ValidationFailed,
			"the tenant id is not a UUID",
		)
		return uuid.Nil, false
	}
	return id, true
}

func finish(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrState):
		httpx.WriteError(w, http.StatusConflict, errcode.TenantInvalidState, err.Error())
	default:
		httpx.WriteError(
			w,
			http.StatusInternalServerError,
			errcode.InternalError,
			"the request failed",
		)
	}
}
