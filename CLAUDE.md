# CLAUDE.md

Guidance for Claude Code in this repository. Respond in Vietnamese; docs (`README.md`, `docs/`) are in
Vietnamese, code, comments and commit messages in English.

## What this is

tenant-manager owns tenants for products built on `../metap` (roadmap 128 in `../metap-docs`): which tenants
exist, their state, and the one database each has. metap itself has no tenancy of its own beyond a
`tenancy.Router` that resolves a tenant id through a registry; this repository supplies that registry.

It is itself a metap service (`app.Main`, one database, `SingleDatabase: true`). Its Go module requires a released
`github.com/metap-org/metap` (pinned in `go.mod`, no `replace`); to try a change spanning both repos use a local, uncommitted
`go work init . ../metap`. Upgrade with `go get github.com/metap-org/metap@vX.Y.Z && go mod tidy`.
Until the release after v1.7.0 it is pinned to a merged commit of metap, for `app.Options.AccountsFor`. Go back to a release then.

## Layout

- `entities/` the `tm.tenants` entity (name, state) and its `provision` action. Importing it registers nothing;
  `entities/submit` does, for the binary only, so a product can import `registry`, `resolve` and `lifecycle`.
- `registry/` `tenancy.TenantRegistry` over the tenants table: an unknown tenant is refused (deleted), never
  served from the shared database.
- `dsn/` a `secrets.Store` resolving a tenant database's DSN from one operator template; the database name is
  derived from the tenant id (`provision.DatabaseName`) and nothing stored can change it.
- `cells/` one `provision.Provisioner` for each server with tenant databases: places new tenants, migrates cell by cell,
  moves a tenant (`move-tenant`). `tm.tenants.cell` says where a tenant is, empty is `default`.
- `provision/` creates and drops a tenant database, migrates it (metap platform migrations, then a product's).
- `accounts/` + `cmd/accounts` a second metap service with a database of its own: people sign in there once, then choose a
  workspace. It says who somebody is; the workspace decides whether they may enter. `lifecycle/members.go` has the list of
  who is where (`tm.tm_memberships`), which only fills the page and opens nothing.
- `actions.go` the provision action. `cmd/tenant-manager` the binary. `migrations/` this service's own tables
  (`go run ./cmd/tenant-manager migrate generate <name>`).

## Rules

- A database is dropped only by `Provisioner.Drop`: called explicitly, or by the deleted-tenant sweep
  (`lifecycle.Service.DropExpired`), which is off unless `TENANT_DROP_AFTER_SECONDS` > 0 and touches only a tenant
  row in state `deleted` for at least that long, never a database with no row.
- The files of a tenant are in the storage of the product, so the product removes them with
  `lifecycle.Service.RunRemoveFiles`, by the same rule and with the same time.
- `cells.Move` never drops the database that counts: the old one is renamed to `moved_*`, and only the sweep above or an
  operator drops it. It must stay safe for a service that has not heard of the move.
- Never store a tenant's DSN or credential per tenant; the template is the one operator secret.
- Tests: unit by default; anything touching Postgres carries `//go:build integration` and uses metap's
  `pkg/testkit` (`METAP_TEST_DATABASE_URL`, a role that may CREATE DATABASE). `go test -tags integration ./...`.
- `signup/` self-service workspace creation, `resolve/` tenant from `X-Tenant-ID`/Host, `platform/` +
  `platformactions.go` support sessions and owner recovery run inside a tenant's own database (through
  `tenancy.Router.PoolFor`, never another tenant's), `entities/ledger.go` the platform's ledgers of those,
  `bootstrap/` the `platform_admin` role. `routes.go` mounts the public routes.
- A platform admin is an account of tenant-manager's own database with role `platform_admin`.
- The router that serves tenant databases (`tenancy.NewRouter(pool, NewRegistryCache(registry.New(pool)), dsnStore)`)
  is separate from the service's own `SingleDatabase` router; `cmd/tenant-manager` builds both.
