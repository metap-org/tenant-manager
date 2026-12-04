package tenantmanager

import (
	"errors"
	"net/http"

	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/crud"
	"github.com/metap-org/metap/pkg/kit/errcode"
	"github.com/metap-org/metap/pkg/web"

	"github.com/metap-org/tenant-manager/lifecycle"
	"github.com/metap-org/tenant-manager/resolve"
	"github.com/metap-org/tenant-manager/signup"
)

// Routes are the HTTP routes tenant-manager adds to metap's generic ones. All are public: nobody has a token
// before they have a workspace, or before the sign-in screen knows which tenant it is for.
//
//	POST /signup/request  {email, password, tenantName, displayName}   always 202 (never says if the address is known)
//	POST /signup/verify   {token}                                      201 {tenantId, memberId, email}
//	GET  /tenant/resolve  Host or X-Tenant-ID                          200 {tenantId}, 404 for an unknown or inactive tenant
//
// With a non-empty lifecycleSecret, /lifecycle/* (package lifecycle) is also served, each request authenticated
// by that shared secret rather than by a session.
func Routes(signups *signup.Service, resolver *resolve.Resolver, lifecycleSvc *lifecycle.Service, lifecycleSecret string) web.Mount {
	return func(r *web.Router, state *web.State) {
		if lifecycleSecret != "" {
			web.SelfAuth(r, state).Mount("/lifecycle", lifecycle.Handler(lifecycleSvc, lifecycleSecret))
		}
		pub := web.Public(r, state)
		pub.Post("/signup/request", func(w http.ResponseWriter, req *http.Request) {
			var body struct {
				Email       string `json:"email"`
				Password    string `json:"password"`
				TenantName  string `json:"tenantName"`
				DisplayName string `json:"displayName"`
			}
			if !web.DecodeJSONBody(w, req, &body) {
				return
			}
			if err := signups.Request(req.Context(), body.Email, body.Password, body.TenantName, body.DisplayName); err != nil {
				web.WriteCrudError(w, signupError(err))
				return
			}
			web.WriteJSON(w, http.StatusAccepted, map[string]any{"data": map[string]bool{"accepted": true}})
		})
		pub.Post("/signup/verify", func(w http.ResponseWriter, req *http.Request) {
			var body struct {
				Token string `json:"token"`
			}
			if !web.DecodeJSONBody(w, req, &body) {
				return
			}
			out, err := signups.Verify(req.Context(), body.Token)
			if err != nil {
				web.WriteCrudError(w, signupError(err))
				return
			}
			web.WriteJSON(w, http.StatusCreated, map[string]any{"data": map[string]string{
				"tenantId": out.TenantID.String(), "memberId": out.MemberID.String(), "email": out.Email}})
		})
		pub.Get("/tenant/resolve", func(w http.ResponseWriter, req *http.Request) {
			id, err := resolver.FromRequest(req)
			if err != nil {
				if errors.Is(err, resolve.ErrUnknown) {
					web.WriteCrudError(w, crud.NewServiceErrorMsg(http.StatusNotFound, errcode.NotFound, "no such tenant"))
					return
				}
				web.WriteCrudError(w, err)
				return
			}
			web.WriteJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"tenantId": id.String()}})
		})
	}
}

func signupError(err error) error {
	switch {
	case errors.Is(err, signup.ErrNameTaken):
		return crud.NewServiceErrorMsg(http.StatusConflict, errcode.ValidationFailed, err.Error())
	case errors.Is(err, signup.ErrInvalidName), errors.Is(err, identity.ErrWeakPassword), errors.Is(err, identity.ErrInvalidEmail):
		return crud.NewServiceErrorMsg(http.StatusBadRequest, errcode.ValidationFailed, err.Error())
	case errors.Is(err, signup.ErrLinkInvalid):
		return crud.NewServiceErrorMsg(http.StatusBadRequest, errcode.ValidationFailed, err.Error())
	}
	return err
}
