// accounts is where the people of a deployment sign in before they choose a workspace, see package accounts.
//
// Environment (besides metap's own: DATABASE_URL, JWKS_KEYS_DIR, SMTP_*, GOOGLE_CLIENT_ID, ...):
//
//	PUBLIC_APP_URL          the address without a workspace, such as https://app.example.com
//	ACCOUNTS_CLIENT_SECRET  the secret the workspaces exchange a code with; the same in the product's services
//	TENANT_MANAGER_URL      tenant-manager from here, such as http://tenant-manager:3000
//	LIFECYCLE_SECRET        the shared secret of tenant-manager's /lifecycle/*
//	ACCOUNTS_PRODUCT_NAME   the name of the product in mails
//
// `accounts migrate up` makes the tables, which are metap's.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/metap-org/metap/pkg/app"
	"github.com/metap-org/metap/pkg/config"
	"github.com/metap-org/metap/pkg/kit/env"
	"github.com/metap-org/metap/pkg/permission"
	"github.com/metap-org/metap/pkg/web"

	"github.com/metap-org/tenant-manager/accounts"
	"github.com/metap-org/tenant-manager/lifecycle"
)

func main() {
	config.MustLoadFileFromEnv()
	opts, err := options()
	if err != nil {
		fmt.Fprintln(os.Stderr, "accounts:", err)
		os.Exit(1)
	}
	app.Main(opts)
}

func options() (app.Options, error) {
	opts := app.Options{
		Name:           "accounts",
		SingleDatabase: true,
		DefaultTenant:  accounts.Tenant,
		// Everybody here is a member of the same tenant, and may not see the others.
		PeopleScopes: func(context.Context, *web.State, *permission.RequestContext) ([]permission.ScopeRef, error) {
			return nil, nil
		},
	}
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		return opts, nil
	}
	url, err := env.Require("TENANT_MANAGER_URL")
	if err != nil {
		return opts, err
	}
	secret, err := env.Require("LIFECYCLE_SECRET")
	if err != nil {
		return opts, err
	}
	manager := &lifecycle.Client{BaseURL: url, Secret: secret}
	opts.AccountsFor = accounts.IsWorkspace(manager)
	opts.Routes = (&accounts.Service{
		Workspaces:  manager,
		ProductName: env.String("ACCOUNTS_PRODUCT_NAME", "workspace"),
	}).Routes
	return opts, nil
}
