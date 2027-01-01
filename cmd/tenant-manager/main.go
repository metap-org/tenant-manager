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
// `tenant-manager sleeper` runs next to the service, puts tenants that nobody uses into the storage and brings them back, see
// cells.Sleeper. `tenant-manager wake-tenant <id>` brings one back by hand.
//
// `tenant-manager index-members` fills the list of who is a member of which workspace, see indexMembers.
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
//	S3_BUCKET, S3_ENDPOINT, S3_REGION, S3_ACCESS_KEY, S3_SECRET_KEY  the storage of the product, for sleeper and wake-tenant
//	TENANT_SLEEP_AFTER_DAYS    how long nobody used a tenant that goes to sleep (default 0 = none does)
//	TENANT_SLEEP_MAX_MB        the largest database that sleeps (default 200, 0 = any)
//	TENANT_PURGE_INTERVAL_SECONDS  how often tenants past their deletion retention are marked deleted (default 3600, 0 = off)
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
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
	"golang.org/x/sync/errgroup"

	"github.com/metap-org/metap/pkg/action"
	"github.com/metap-org/metap/pkg/app"
	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/config"
	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/kit/httpx"
	"github.com/metap-org/metap/pkg/kit/httpx/router"
	"github.com/metap-org/metap/pkg/kit/standard"
	"github.com/metap-org/metap/pkg/storage/s3store"
	"github.com/metap-org/metap/pkg/tenancy"
	"github.com/metap-org/metap/pkg/web"
	"github.com/metap-org/metap/pkg/web/middleware"

	tenantmanager "github.com/metap-org/tenant-manager"
	"github.com/metap-org/tenant-manager/cells"
	"github.com/metap-org/tenant-manager/dsn"
	"github.com/metap-org/tenant-manager/entities"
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
		slices.Contains(
			[]string{
				"migrate-tenants",
				"move-tenant",
				"limit-tenant",
				"sleeper",
				"wake-tenant",
				"index-members",
			},
			os.Args[1],
		) {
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

// indexMembers asks each workspace who its members are, for the list of workspaces of a person. A suspended one is there
// too, as it can open again. A workspace reports changes itself, so this is for those from before it did. One that fails does not stop the others.
func indexMembers(ctx context.Context, pool *pgxpool.Pool, store *dsn.Store, out io.Writer) error {
	tenants := registry.New(pool)
	router := tenancy.NewRouterForRegistry(pool, tenants, store)
	router.KeepIdentityWithTenant()
	directory := &lifecycle.Service{Pool: pool}
	all, err := tenants.List(ctx)
	if err != nil {
		return err
	}
	done, failed := 0, 0
	for _, t := range all {
		if t.Status != tenancy.StatusActive && t.Status != tenancy.StatusSuspended {
			continue
		}
		if err := indexOne(ctx, router, directory, t.ID); err != nil {
			failed++
			fmt.Fprintf(out, "%s failed: %v\n", t.ID, err)
			continue
		}
		done++
	}
	fmt.Fprintf(out, "%d indexed, %d failed\n", done, failed)
	var asleep int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE deleted = false AND coalesce(%q, '') <> ''`,
		entities.TableName, entities.FieldSleep)).
		Scan(&asleep); err != nil {
		return err
	}
	if asleep > 0 {
		fmt.Fprintf(
			out,
			"%d sleep and were left out: wake them with wake-tenant and run this again\n",
			asleep,
		)
	}
	if failed > 0 {
		return errors.New("not every workspace was indexed, run it again")
	}
	return nil
}

func indexOne(
	ctx context.Context,
	router *tenancy.Router,
	directory *lifecycle.Service,
	id uuid.UUID,
) error {
	pool, err := router.IdentityPoolToReopen(ctx, id)
	if err != nil {
		return err
	}
	var at time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		return err
	}
	people, err := identity.People(ctx, pool)
	if err != nil {
		return err
	}
	return directory.ReportMembers(ctx, id, at, people)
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
	config, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}
	config.MaxConns = max(config.MaxConns, cells.SleeperConnections)
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("connecting with DATABASE_URL: %w", err)
	}
	defer pool.Close()
	if name == "limit-tenant" {
		return limitTenant(ctx, registry.New(pool), args, os.Stdout)
	}
	all, store, err := openCells(ctx, pool)
	if err != nil {
		return err
	}
	defer all.Close()
	switch name {
	case "move-tenant":
		return moveTenant(ctx, all, args, os.Stdout)
	case "index-members":
		return indexMembers(ctx, pool, store, os.Stdout)
	case "sleeper", "wake-tenant":
		return sleeping(ctx, all, name, args)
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
			signups := &signup.Service{
				Pool:        state.Pool,
				Provisioner: w.cells,
				TenantPool:  w.router.PoolFor,
				Mailer:      state.Mailer,
				BaseDomain:  baseDomain,
			}
			lc.Maker = signups
			tenantmanager.Routes(signups,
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

// sleeping runs the sleeper, or wakes one tenant by hand. Both need the tools of Postgres.
func sleeping(ctx context.Context, all *cells.Cells, name string, args []string) error {
	bucket, err := env.Require("S3_BUCKET")
	if err != nil {
		return err
	}
	storage, err := s3store.NewS3ObjectStore(ctx, s3store.S3ObjectStoreConfig{
		Bucket:         bucket,
		EndpointURL:    os.Getenv("S3_ENDPOINT"),
		Region:         cmp.Or(os.Getenv("S3_REGION"), "us-east-1"),
		AccessKey:      os.Getenv("S3_ACCESS_KEY"),
		SecretKey:      os.Getenv("S3_SECRET_KEY"),
		ForcePathStyle: true,
	})
	if err != nil {
		return err
	}
	s := &cells.Sleeper{
		Cells:    all,
		Storage:  storage,
		Idle:     time.Duration(env.Int("TENANT_SLEEP_AFTER_DAYS", 0)) * 24 * time.Hour,
		MaxBytes: int64(env.Int("TENANT_SLEEP_MAX_MB", 200)) << 20,
	}
	if name == "sleeper" {
		return runSleeper(ctx, s, os.Getenv("INTERNAL_PORT"))
	}
	if len(args) != 1 {
		return errors.New("usage: tenant-manager wake-tenant <id>")
	}
	id, err := uuid.Parse(args[0])
	if err != nil {
		return err
	}
	return s.WakeUp(ctx, id)
}

// runSleeper runs s until ctx ends. With a port, /metrics, /health and /ready are there: this program has no other address.
func runSleeper(ctx context.Context, s *cells.Sleeper, port string) error {
	slog.Info("tenant-manager: the sleeper runs", "idle", s.Idle.String())
	group, ctx := errgroup.WithContext(ctx)
	if port != "" && port != "0" {
		metrics := middleware.NewMetricsRegistry()
		s.Measures = cells.NewSleeperMeasures(metrics.Registry)
		metrics.Watch(ctx, 15*time.Second, map[string]func(context.Context) error{
			"database": s.Pool.Ping,
		})
		mux := router.New()
		mux.Handle("GET /metrics", metrics.Handler())
		well := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }
		// It tries again by itself when the database is away, so a new start would not help.
		mux.HandleFunc("GET /health", well)
		mux.HandleFunc("GET /ready", well)
		group.Go(func() error {
			return httpx.ServeContext(
				ctx, httpx.NewServer(":"+port, mux), httpx.DefaultShutdownTimeout,
			)
		})
	}
	group.Go(func() error { return s.Run(ctx) })
	if err := group.Wait(); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
