// tenant-manager is the service that owns tenants: which exist, what state they are in, and the
// one database each has. A product plugs its registry into metap's tenancy.Router
// (see package registry); this binary is the administration side.
//
// `tenant-manager migrate-tenants` migrates the databases of all tenants and ends. Run it with each
// release that has new migrations, before the product's new version starts.
//
// Environment (besides metap's own: DATABASE_URL, JWKS_KEYS_DIR, ...):
//
//	TENANT_ADMIN_DATABASE_URL  a role that may CREATE and DROP DATABASE on the tenant server
//	TENANT_DSN_TEMPLATE        connection string with {database}, e.g. postgres://app:pw@db/{database}
//	PRODUCT_NAME               the product whose migrations a new tenant database gets (optional)
//	PRODUCT_MIGRATIONS_DIR     that product's migration directory (optional)
//	TENANT_BASE_DOMAIN         domain the workspaces' addresses are under, e.g. app.example.com; signup then asks for an address (optional)
//	LIFECYCLE_SECRET           shared secret of /lifecycle/* (a product service's lifecycle.Client); unset serves none
//	TENANT_PURGE_INTERVAL_SECONDS  how often tenants past their deletion retention are marked deleted (default 3600, 0 = off)
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/metap-org/metap/pkg/kit/env"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/app"
	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/config"
	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/kit/standard"
	"github.com/metap-org/metap/pkg/tenancy"
	"github.com/metap-org/metap/pkg/web"

	tenantmanager "github.com/metap-org/tenant-manager"
	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/lifecycle"
	"github.com/metap-org/tenant-manager/migrations"
	"github.com/metap-org/tenant-manager/platform"
	"github.com/metap-org/tenant-manager/provision"
	"github.com/metap-org/tenant-manager/registry"
	"github.com/metap-org/tenant-manager/resolve"
	"github.com/metap-org/tenant-manager/signup"

	_ "github.com/metap-org/tenant-manager/bootstrap"
	_ "github.com/metap-org/tenant-manager/entities/submit"
)

func main() {
	config.MustLoadFileFromEnv()
	if len(os.Args) > 1 && os.Args[1] == "migrate-tenants" {
		if err := migrateTenants(context.Background(), os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "migrate-tenants:", err)
			os.Exit(1)
		}
		return
	}
	app.Main(options())
}

// migrateTenants brings the database of every active and suspended tenant to the migrations of this
// release: those of metap, then the product's. A new tenant gets them when it is provisioned. It can
// run again, also after a failure, and next to a running service.
func migrateTenants(ctx context.Context, out io.Writer) error {
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("connecting with DATABASE_URL: %w", err)
	}
	defer pool.Close()
	p, _, err := provisioner(ctx)
	if err != nil {
		return err
	}
	defer p.Admin.Close()
	tenants, err := registry.New(pool).List(ctx)
	if err != nil {
		return fmt.Errorf("listing the tenants: %w", err)
	}
	ids := make([]uuid.UUID, 0, len(tenants))
	for _, tenant := range tenants {
		ids = append(ids, tenant.ID)
	}
	failed := 0
	err = p.UpgradeAll(
		ctx,
		ids,
		env.Int("MIGRATE_TENANTS_PARALLEL", 4),
		func(id uuid.UUID, err error) {
			if err != nil {
				failed++
				fmt.Fprintf(out, "%s failed\n", id)
				return
			}
			fmt.Fprintf(out, "%s ok\n", id)
		},
	)
	fmt.Fprintf(out, "%d migrated, %d failed\n", len(ids)-failed, failed)
	return err
}

func options() app.Options {
	// The provisioner and the tenants' router are built once, on first use, and shared by the actions and the routes.
	var (
		once sync.Once
		w    *wiring
		werr error
	)
	get := func(state *web.State) (*wiring, error) {
		once.Do(func() { w, werr = wire(context.Background(), state) })
		return w, werr
	}
	return app.Options{
		Name:          "tenant-manager",
		Migrations:    migrations.FS,
		MigrationsDir: "migrations",
		// tenant-manager's own data lives in one database; the tenants it manages do not.
		SingleDatabase: true,
		Actions: func(state *web.State, reg *action.Registry) error {
			w, err := get(state)
			if err != nil {
				return err
			}
			return tenantmanager.RegisterActions(w.provisioner, tenantmanager.PlatformActions{
				Ops:       &platform.Service{Pool: w.router.PoolFor},
				Directory: w.directory(state),
				Notify:    tenantmanager.Notifier{Mailer: state.Mailer},
			})(state, reg)
		},
		Routes: func(r *web.Router, state *web.State) {
			w, err := get(state)
			if err != nil {
				slog.Error("tenant-manager: wiring the routes", standard.LogError, err)
				os.Exit(1)
			}
			baseDomain := os.Getenv("TENANT_BASE_DOMAIN")
			if err := signup.CheckBaseDomain(baseDomain); err != nil {
				slog.Error("tenant-manager: TENANT_BASE_DOMAIN", standard.LogError, err)
				os.Exit(1)
			}
			lc := &lifecycle.Service{Pool: state.Pool}
			// Off unless TENANT_DROP_AFTER_SECONDS > 0: dropping a database cannot be undone.
			if secs := env.Int("TENANT_DROP_AFTER_SECONDS", 0); secs > 0 {
				lc.Databases = w.provisioner
				lc.DropAfter = time.Duration(secs) * time.Second
			}
			if secs := env.Int("TENANT_PURGE_INTERVAL_SECONDS", 3600); secs > 0 {
				go lc.RunPurge(context.Background(), time.Duration(secs)*time.Second)
			}
			tenantmanager.Routes(&signup.Service{
				Pool:        state.Pool,
				Provisioner: w.provisioner,
				TenantPool:  w.router.PoolFor,
				Mailer:      state.Mailer,
				BaseDomain:  baseDomain,
			},
				resolve.New(state.Pool), lc, os.Getenv("LIFECYCLE_SECRET"))(r, state)
		},
	}
}

// wiring is what the actions and routes share.
type wiring struct {
	provisioner *provision.Provisioner
	router      *tenancy.Router // routes a tenant id to that tenant's own database
}

func wire(ctx context.Context, state *web.State) (*wiring, error) {
	p, store, err := provisioner(ctx)
	if err != nil {
		return nil, err
	}
	router := tenancy.NewRouterForRegistry(state.Pool, registry.New(state.Pool), store)
	return &wiring{
		provisioner: p,
		router:      router,
	}, nil
}

// directory finds the caller's address among tenant-manager's own accounts.
func (w *wiring) directory(state *web.State) tenantmanager.Directory {
	return func(ctx context.Context, u *action.Unit) (string, error) {
		id, err := uuid.Parse(u.RC.UserID)
		if err != nil {
			return "", err
		}
		m, err := identity.GetMember(ctx, state.Pool, u.Tenant, id)
		if err != nil {
			return "", err
		}
		return m.Email, nil
	}
}

func provisioner(ctx context.Context) (*provision.Provisioner, *dsn.Store, error) {
	adminURL, template := os.Getenv("TENANT_ADMIN_DATABASE_URL"), os.Getenv("TENANT_DSN_TEMPLATE")
	if adminURL == "" || template == "" {
		return nil, nil, fmt.Errorf(
			"TENANT_ADMIN_DATABASE_URL and TENANT_DSN_TEMPLATE are required",
		)
	}
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting with TENANT_ADMIN_DATABASE_URL: %w", err)
	}
	store, err := dsn.NewStore(template, nil)
	if err != nil {
		return nil, nil, err
	}
	product := dbmigrate.Product{Name: os.Getenv("PRODUCT_NAME")}
	if dir := os.Getenv("PRODUCT_MIGRATIONS_DIR"); dir != "" {
		product.FS = os.DirFS(dir)
	}
	return &provision.Provisioner{
		Admin:   admin,
		DSN:     store.For,
		Migrate: provision.ProductMigrations(product),
	}, store, nil
}
