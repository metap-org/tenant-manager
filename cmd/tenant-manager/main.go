// tenant-manager is the service that owns tenants: which exist, what state they are in, and the
// one database each has. A product plugs its registry into metap's tenancy.Router
// (see package registry); this binary is the administration side.
//
// Environment (besides metap's own: DATABASE_URL, JWKS_KEYS_DIR, ...):
//
//	TENANT_ADMIN_DATABASE_URL  a role that may CREATE and DROP DATABASE on the tenant server
//	TENANT_DSN_TEMPLATE        connection string with {database}, e.g. postgres://app:pw@db/{database}
//	PRODUCT_NAME               the product whose migrations a new tenant database gets (optional)
//	PRODUCT_MIGRATIONS_DIR     that product's migration directory (optional)
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/app"
	"github.com/metap-org/metap/pkg/config"
	"github.com/metap-org/metap/pkg/crud"
	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/web"

	tenantmanager "github.com/metap-org/tenant-manager"
	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/migrations"
	"github.com/metap-org/tenant-manager/provision"

	_ "github.com/metap-org/tenant-manager/entities"
)

func main() {
	config.MustLoadFileFromEnv()
	app.Main(options())
}

func options() app.Options {
	return app.Options{
		Name:          "tenant-manager",
		Migrations:    migrations.FS,
		MigrationsDir: "migrations",
		// tenant-manager's own data lives in one database; the tenants it manages do not.
		SingleDatabase: true,
		Actions: func(state *web.State, reg *crud.ActionRegistry) error {
			p, err := provisioner(context.Background())
			if err != nil {
				return err
			}
			return tenantmanager.RegisterActions(p)(state, reg)
		},
	}
}

func provisioner(ctx context.Context) (*provision.Provisioner, error) {
	adminURL, template := os.Getenv("TENANT_ADMIN_DATABASE_URL"), os.Getenv("TENANT_DSN_TEMPLATE")
	if adminURL == "" || template == "" {
		return nil, fmt.Errorf("TENANT_ADMIN_DATABASE_URL and TENANT_DSN_TEMPLATE are required")
	}
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		return nil, fmt.Errorf("connecting with TENANT_ADMIN_DATABASE_URL: %w", err)
	}
	store, err := dsn.NewStore(template, nil)
	if err != nil {
		return nil, err
	}
	product := dbmigrate.Product{Name: os.Getenv("PRODUCT_NAME")}
	if dir := os.Getenv("PRODUCT_MIGRATIONS_DIR"); dir != "" {
		product.FS = os.DirFS(dir)
	}
	return &provision.Provisioner{Admin: admin, DSN: store.For, Migrate: provision.ProductMigrations(product)}, nil
}
