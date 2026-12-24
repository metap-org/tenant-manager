package provision

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Grant lets role read and write the rows of every table in the database of dsn, and nothing more: it can
// change no table and drop nothing. The caller owns the tables. It must run after migrations, as a new table has no grants.
func Grant(ctx context.Context, dsn, role string) error {
	// Parsed as that of a pool, as a plain connection would send pool_max_conns to the server.
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, config.ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx)) //nolint:errcheck
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p') AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
			ORDER BY 1`)
		if err != nil {
			return err
		}
		schemas, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		to := pgx.Identifier{role}.Sanitize()
		for _, name := range schemas {
			schema := pgx.Identifier{name}.Sanitize()
			if _, err := tx.Exec(ctx, fmt.Sprintf(`
				GRANT USAGE ON SCHEMA %[1]s TO %[2]s;
				GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %[1]s TO %[2]s;
				GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %[1]s TO %[2]s`, schema, to)); err != nil {
				return fmt.Errorf("schema %s: %w", name, err)
			}
		}
		return nil
	})
}
