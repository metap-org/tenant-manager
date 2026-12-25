// tenant-manager is the service that owns tenants: which exist, what state they are in, and the
// one database each has. A product plugs its registry into metap's tenancy.Router
// (see package registry); this binary is the administration side.
//
// `tenant-manager migrate-tenants` migrates the databases of all tenants and ends. Run it with each
// release that has new migrations, before the product's new version starts.
//
// `tenant-manager move-tenant <id> <cell>` takes a tenant to another server, see package cells.
//
// `tenant-manager limit-tenant <id> [name=number]...` shows and changes the limits of a tenant, see registry.SetLimits.
//
// Environment (besides metap's own: DATABASE_URL, JWKS_KEYS_DIR, ...):
//
//	TENANT_ADMIN_DATABASE_URL  a role that may CREATE and DROP DATABASE on the tenant server
//	TENANT_DSN_TEMPLATE        connection string with {database}, e.g. postgres://app:pw@db/{database}
//	TENANT_APP_ROLE            the role with which the product connects, when it is not the one of TENANT_DSN_TEMPLATE. It gets
//	                           the right to read and write rows, and may change no table (optional)
//	TENANT_CELLS               more servers, such as "canary,b" (optional). Each has the two settings above with its
//	                           name at the end: TENANT_DSN_TEMPLATE_B. Those without a name are the cell "default"
//	TENANT_NEW_CELLS           the cells for new tenants; the one with the fewest gets it (default: default)
//	TENANT_JOBS_DATABASE       the database of the product in each cell, when each cell has its own: move-tenant takes the
//	                           waiting jobs of the tenant along (optional)
//	PRODUCT_NAME               the product whose migrations a new tenant database gets (optional)
//	PRODUCT_MIGRATIONS_DIR     that product's migration directory (optional)
//	TENANT_BASE_DOMAIN         domain the workspaces' addresses are under, e.g. app.example.com; signup then asks for an address (optional)
//	LIFECYCLE_SECRET           shared secret of /lifecycle/* (a product service's lifecycle.Client); unset serves none
//	AUDIT_KEEP_MONTHS          months of history older than this many leave the databases of the tenants, once the product has
//	                           them in its storage, see cells.KeepHistory (default 0 = all stay)
//	TENANT_PURGE_INTERVAL_SECONDS  how often tenants past their deletion retention are marked deleted (default 3600, 0 = off)
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	"github.com/metap-org/tenant-manager/cells"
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
	if len(os.Args) > 1 &&
		slices.Contains([]string{"migrate-tenants", "move-tenant", "limit-tenant"}, os.Args[1]) {
		if err := command(os.Args[1], os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[1], err)
			os.Exit(1)
		}
		return
	}
	app.Main(options())
}

// migrateTenants brings the database of every active and suspended tenant to the migrations of this
// release: those of metap, then the product's. A new tenant gets them when it is provisioned. It can
// run again, also after a failure, and next to a running service.
func migrateTenants(ctx context.Context, all *cells.Cells, out io.Writer) error {
	ok, failed := 0, 0
	err := all.UpgradeAll(
		ctx,
		env.Int("MIGRATE_TENANTS_PARALLEL", 4),
		func(cell string, id uuid.UUID, err error) {
			if err != nil {
				failed++
				fmt.Fprintf(out, "%s %s failed\n", cell, id)
				return
			}
			ok++
			fmt.Fprintf(out, "%s %s ok\n", cell, id)
		},
	)
	fmt.Fprintf(out, "%d migrated, %d failed\n", ok, failed)
	return err
}

// moveTenant is `move-tenant <id> <cell>` and `move-tenant <id> --cancel`.
func moveTenant(ctx context.Context, all *cells.Cells, args []string, out io.Writer) error {
	if len(args) != 2 {
		return errors.New("use move-tenant <tenant id> <cell>, or move-tenant <tenant id> --cancel")
	}
	id, err := uuid.Parse(args[0])
	if err != nil {
		return err
	}
	if args[1] == "--cancel" {
		return all.Cancel(ctx, id)
	}
	return all.Move(ctx, id, args[1], func(line string) { fmt.Fprintln(out, line) })
}

// limitTenant is `limit-tenant <id> [name=number]...`. Without a number the tenant has the limit of everybody again.
func limitTenant(
	ctx context.Context,
	tenants *registry.Registry,
	args []string,
	out io.Writer,
) error {
	if len(args) == 0 {
		return errors.New("use limit-tenant <tenant id> [name=number]")
	}
	id, err := uuid.Parse(args[0])
	if err != nil {
		return err
	}
	change := map[string]*int64{}
	for _, arg := range args[1:] {
		name, value, ok := strings.Cut(arg, "=")
		if !ok {
			return fmt.Errorf("%q is not name=number", arg)
		}
		change[name] = nil
		if value != "" {
			limit, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return fmt.Errorf("%q is not name=number", arg)
			}
			change[name] = &limit
		}
	}
	var limits map[string]int64
	if len(change) > 0 {
		limits, err = tenants.SetLimits(ctx, id, change)
	} else {
		limits, err = tenants.Limits(ctx, id)
	}
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(limits)) {
		fmt.Fprintf(out, "%s=%d\n", name, limits[name])
	}
	if len(limits) == 0 {
		fmt.Fprintln(out, "no limits of its own")
	}
	return nil
}

// command runs what is no service: it works on the tenants and ends.
func command(name string, args []string) error {
	// A move that is told to stop opens the tenant again.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("connecting with DATABASE_URL: %w", err)
	}
	defer pool.Close()
	if name == "limit-tenant" {
		return limitTenant(ctx, registry.New(pool), args, os.Stdout)
	}
	all, _, err := openCells(ctx, pool)
	if err != nil {
		return err
	}
	defer all.Close()
	if name == "move-tenant" {
		return moveTenant(ctx, all, args, os.Stdout)
	}
	if role := os.Getenv("TENANT_APP_ROLE"); role != "" {
		if err := registry.Grant(ctx, pool, role); err != nil {
			return err
		}
	}
	return migrateTenants(ctx, all, os.Stdout)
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
			return tenantmanager.RegisterActions(w.cells, tenantmanager.PlatformActions{
				Ops:       &platform.Service{Pool: w.router.PoolFor},
				Directory: w.directory(state),
				Notify:    tenantmanager.Notifier{Mailer: state.Mailer},
				Lifecycle: &lifecycle.Service{Pool: state.Pool},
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
				lc.Databases = w.cells
				lc.DropAfter = time.Duration(secs) * time.Second
			}
			go w.cells.RunKeepHistory(context.Background(), env.Int("AUDIT_KEEP_MONTHS", 0))
			if secs := env.Int("TENANT_PURGE_INTERVAL_SECONDS", 3600); secs > 0 {
				go lc.RunPurge(context.Background(), time.Duration(secs)*time.Second)
			}
			tenantmanager.Routes(&signup.Service{
				Pool:        state.Pool,
				Provisioner: w.cells,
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
	cells  *cells.Cells
	router *tenancy.Router // routes a tenant id to that tenant's own database
}

func wire(ctx context.Context, state *web.State) (*wiring, error) {
	all, store, err := openCells(ctx, state.Pool)
	if err != nil {
		return nil, err
	}
	router := tenancy.NewRouterForRegistry(state.Pool, registry.New(state.Pool), store)
	return &wiring{
		cells:  all,
		router: router,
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

// openCells connects to the servers with the tenant databases. pool is tenant-manager's own database.
func openCells(ctx context.Context, pool *pgxpool.Pool) (*cells.Cells, *dsn.Store, error) {
	store, err := dsn.FromEnv(nil)
	if err != nil {
		return nil, nil, err
	}
	product := dbmigrate.Product{Name: os.Getenv("PRODUCT_NAME")}
	if dir := os.Getenv("PRODUCT_MIGRATIONS_DIR"); dir != "" {
		product.FS = os.DirFS(dir)
	}
	all, err := cells.FromEnv(ctx, pool, store, provision.ProductMigrations(product))
	return all, store, err
}
