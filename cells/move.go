package cells

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/metap-org/metap/pkg/kit/standard"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
)

// ErrBusy: another process moves this tenant now.
var ErrBusy = errors.New("somebody moves this tenant now")

// retired starts the name of a database that Move left behind. No service finds it under this name.
const retired = "moved_"

// Move takes the database of a tenant to another cell. Nobody is served meanwhile: about a minute, and as long as
// the copy takes. It needs pg_dump and pg_restore, not older than the server it comes from and not newer than the
// one it goes to.
//
// The old database refuses writes before the copy starts, also those of a service that has not heard of the move.
// When something fails before the end, the tenant stays where it was. When this process dies, the tenant stays
// closed until Move runs again with the same cell, or Cancel. The old database is kept under another name.
func (c *Cells) Move(ctx context.Context, id uuid.UUID, to string, say func(string)) error {
	target, err := c.named(to)
	if err != nil {
		return err
	}
	return c.alone(ctx, id, func() error {
		at, err := c.row(ctx, id)
		if err != nil {
			return err
		}
		if at.state != entities.StateActive && at.state != entities.StateSuspended {
			return fmt.Errorf("a tenant that is %s cannot move", at.state)
		}
		if at.sleep != "" {
			return errors.New("this tenant sleeps, and has no database to move: wake it first")
		}
		if at.movingTo != "" && at.movingTo != to {
			return fmt.Errorf("a move to %s did not end: run that again, or cancel it", at.movingTo)
		}
		if at.cell == to {
			say("The database is in this cell already.")
			return c.retireOthers(ctx, id, target, say)
		}
		source, err := c.named(at.cell)
		if err != nil {
			return err
		}
		if err := c.check(ctx, id, source, target, at.movingTo != ""); err != nil {
			return err
		}
		if err := c.set(ctx, id, entities.FieldMovingTo, to); err != nil {
			return err
		}
		if at.state == entities.StateActive {
			say(fmt.Sprintf("Closed. Waiting %s until every service knows.", c.Wait))
		}
		err = c.copy(ctx, id, source, target, at.state == entities.StateActive, say)
		if err == nil {
			err = c.switchTo(ctx, id, to)
		}
		if err != nil {
			return c.giveUp(ctx, id, source, target, err)
		}
		say("Open in the new cell.")
		return c.retireOthers(ctx, id, target, say)
	})
}

// Cancel opens a tenant again whose Move did not end.
func (c *Cells) Cancel(ctx context.Context, id uuid.UUID) error {
	return c.alone(ctx, id, func() error {
		at, err := c.row(ctx, id)
		if err != nil {
			return err
		}
		if at.movingTo == "" {
			return errors.New("this tenant does not move")
		}
		source, err := c.named(at.cell)
		if err != nil {
			return err
		}
		target, err := c.named(at.movingTo)
		if err != nil {
			return err
		}
		return c.undo(ctx, id, source, target)
	})
}

// alone keeps two moves of one tenant apart.
func (c *Cells) alone(ctx context.Context, id uuid.UUID, do func() error) error {
	conn, err := c.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	key := "tenant-manager.move:" + id.String()
	var mine bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, key).
		Scan(&mine); err != nil {
		return err
	}
	if !mine {
		return ErrBusy
	}
	defer func() {
		if _, err := conn.Exec(
			context.WithoutCancel(ctx),
			`SELECT pg_advisory_unlock(hashtextextended($1, 0))`,
			key,
		); err != nil {
			// A connection that keeps the lock must not go back to the pool.
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	return do()
}

// check finds what would stop the move, before anybody notices it.
func (c *Cells) check(ctx context.Context, id uuid.UUID, source, target *Cell, again bool) error {
	if err := fits(ctx, source, target); err != nil {
		return err
	}
	there, err := source.has(ctx, provision.DatabaseName(id))
	if err != nil {
		return err
	}
	if !there {
		return fmt.Errorf("cell %s has no database of this tenant", source.Name)
	}
	there, err = target.has(ctx, provision.DatabaseName(id))
	if err != nil {
		return err
	}
	if there && !again {
		return fmt.Errorf(
			"cell %s has a database %s already, and nobody knows why: look at it, and drop it by hand",
			target.Name,
			provision.DatabaseName(id),
		)
	}
	return nil
}

// fits compares the versions of the tools with those of the servers. pg_dump refuses a newer server, and
// pg_restore sends settings that an older one does not know.
func fits(ctx context.Context, source, target *Cell) error {
	from, err := source.major(ctx)
	if err != nil {
		return err
	}
	to, err := target.major(ctx)
	if err != nil {
		return err
	}
	if from > to {
		return fmt.Errorf(
			"cell %s has Postgres %d, and cell %s has %d: a tenant cannot move to an older one",
			source.Name, from, target.Name, to,
		)
	}
	for _, name := range []string{"pg_dump", "pg_restore"} {
		said, err := exec.CommandContext(ctx, name, "--version").Output()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		version, err := majorOf(string(said))
		if err != nil {
			return err
		}
		if version < from || version > to {
			return fmt.Errorf(
				"%s is of Postgres %d, and this needs %d to %d",
				name,
				version,
				from,
				to,
			)
		}
	}
	return nil
}

var toolVersion = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

// majorOf reads what a tool of Postgres says for --version, such as "pg_dump (PostgreSQL) 16.4 (Debian ...)".
func majorOf(said string) (int, error) {
	found := toolVersion.FindStringSubmatch(said)
	if found == nil {
		return 0, fmt.Errorf("no version of Postgres in %q", said)
	}
	return strconv.Atoi(found[1])
}

func (c *Cell) major(ctx context.Context) (int, error) {
	var version int
	err := c.Admin.QueryRow(ctx, `SELECT current_setting('server_version_num')::int / 10000`).
		Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("asking cell %s: %w", c.Name, err)
	}
	return version, nil
}

func (c *Cells) copy(
	ctx context.Context, id uuid.UUID, source, target *Cell, wait bool, say func(string),
) error {
	if wait {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.Wait):
		}
	}
	if err := source.freeze(ctx, id); err != nil {
		return fmt.Errorf("stopping writes: %w", err)
	}
	name := pgx.Identifier{provision.DatabaseName(id)}.Sanitize()
	// What is there is a copy that did not end: check looked, and nobody uses this cell for the tenant.
	if err := target.Drop(ctx, id); err != nil {
		return err
	}
	if _, err := target.Admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		return fmt.Errorf("creating the new database: %w", err)
	}
	say("Copying.")
	from, err := source.DSN(provision.DatabaseName(id))
	if err != nil {
		return err
	}
	into, err := target.DSN(provision.DatabaseName(id))
	if err != nil {
		return err
	}
	if err := pipe(ctx, from, into); err != nil {
		return err
	}
	// The copy has no grants: their role could be missing in the other cell.
	if err := target.Open(ctx, provision.DatabaseName(id), into); err != nil {
		return err
	}
	return same(ctx, from, into)
}

// switchTo is the moment of the move: before it the old database counts, and after it the new one.
func (c *Cells) switchTo(ctx context.Context, id uuid.UUID, to string) error {
	_, err := c.Pool.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET %q = $2, %q = NULL, updated_at = now(), version = version + 1
		 WHERE id = $1 AND %q = $2`,
		entities.TableName,
		entities.FieldCell,
		entities.FieldMovingTo,
		entities.FieldMovingTo,
	), id, to)
	return err
}

// giveUp opens the tenant in its old cell, unless the switch happened and only its answer was lost.
func (c *Cells) giveUp(ctx context.Context, id uuid.UUID, source, target *Cell, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	at, err := c.row(ctx, id)
	if err != nil {
		return errors.Join(cause, err, errors.New("the tenant may be closed: run the move again"))
	}
	if at.cell == target.Name {
		return errors.Join(cause, errors.New("the tenant did move: run the move again, to end it"))
	}
	if err := c.undo(ctx, id, source, target); err != nil {
		return errors.Join(
			cause,
			err,
			errors.New("the tenant is closed: run the move again, or cancel it"),
		)
	}
	return fmt.Errorf("the tenant stays in cell %s: %w", source.Name, cause)
}

func (c *Cells) undo(ctx context.Context, id uuid.UUID, source, target *Cell) error {
	if _, err := source.Admin.Exec(ctx, fmt.Sprintf(
		`ALTER DATABASE %s RESET default_transaction_read_only`,
		pgx.Identifier{provision.DatabaseName(id)}.Sanitize())); err != nil {
		return fmt.Errorf("allowing writes again: %w", err)
	}
	// Connections that were opened meanwhile do not see the change.
	if err := source.disconnect(ctx, provision.DatabaseName(id)); err != nil {
		return err
	}
	if err := c.set(ctx, id, entities.FieldMovingTo, ""); err != nil {
		return err
	}
	if err := target.Drop(ctx, id); err != nil {
		slog.Warn("a copy is left", "cell", target.Name, "tenant_id", id, standard.LogError, err)
	}
	return nil
}

func (c *Cells) set(ctx context.Context, id uuid.UUID, field, value string) error {
	_, err := c.Pool.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET %q = nullif($2, ''), updated_at = now(), version = version + 1 WHERE id = $1`,
		entities.TableName,
		field,
	), id, value)
	return err
}

// retireOthers renames the databases of the tenant that no longer count, so that nobody reads old data.
func (c *Cells) retireOthers(
	ctx context.Context,
	id uuid.UUID,
	current *Cell,
	say func(string),
) error {
	for i := range c.All {
		cell := &c.All[i]
		if cell.Name == current.Name {
			continue
		}
		if err := c.moveJobs(ctx, id, cell, current); err != nil {
			return fmt.Errorf(
				"the tenant moved, but its jobs are still in cell %s: run the move again: %w",
				cell.Name, err,
			)
		}
		there, err := cell.has(ctx, provision.DatabaseName(id))
		if err != nil {
			return fmt.Errorf("looking for the old database in cell %s: %w", cell.Name, err)
		}
		if !there {
			continue
		}
		name, err := cell.retire(ctx, id)
		if err != nil {
			return fmt.Errorf(
				"the tenant moved, but cell %s has its old database under the same name: "+
					"run the move again: %w",
				cell.Name,
				err,
			)
		}
		say(fmt.Sprintf("The old database is %s in cell %s.", name, cell.Name))
	}
	return nil
}

// retire renames the database of a tenant. A service may try to connect all the time, so nobody can meanwhile.
func (c *Cell) retire(ctx context.Context, id uuid.UUID) (string, error) {
	old := pgx.Identifier{provision.DatabaseName(id)}.Sanitize()
	name := fmt.Sprintf("%s%x_%d", retired, [16]byte(id), time.Now().Unix())
	if _, err := c.Admin.Exec(ctx, "ALTER DATABASE "+old+" ALLOW_CONNECTIONS false"); err != nil {
		return "", err
	}
	if err := c.disconnect(ctx, provision.DatabaseName(id)); err != nil {
		return "", err
	}
	renamed := pgx.Identifier{name}.Sanitize()
	if _, err := c.Admin.Exec(ctx, "ALTER DATABASE "+old+" RENAME TO "+renamed); err != nil {
		return "", err
	}
	_, err := c.Admin.Exec(ctx, "ALTER DATABASE "+renamed+" ALLOW_CONNECTIONS true")
	return name, err
}

// DropRetired drops the databases that Move left behind before this time.
func (c *Cells) DropRetired(ctx context.Context, before time.Time) ([]string, error) {
	var (
		dropped []string
		failed  []error
	)
	for i := range c.All {
		cell := &c.All[i]
		names, err := cell.retiredBefore(ctx, retired, before)
		if err != nil {
			failed = append(failed, fmt.Errorf("cell %s: %w", cell.Name, err))
			continue
		}
		for _, name := range names {
			if err := cell.dropNamed(ctx, name); err != nil {
				failed = append(failed, fmt.Errorf("cell %s: %w", cell.Name, err))
				continue
			}
			dropped = append(dropped, name)
		}
	}
	return dropped, errors.Join(failed...)
}

func (c *Cell) dropRetired(ctx context.Context, id uuid.UUID) error {
	names, err := c.retiredBefore(ctx, fmt.Sprintf("%s%x_", retired, [16]byte(id)), time.Now())
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := c.dropNamed(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (c *Cell) retiredBefore(
	ctx context.Context,
	prefix string,
	before time.Time,
) ([]string, error) {
	rows, err := c.Admin.Query(ctx, `
		SELECT datname FROM pg_database
		WHERE datname ~ '^moved_[0-9a-f]{32}_[0-9]+$' AND starts_with(datname, $1)
			AND split_part(datname, '_', 3)::bigint <= $2 ORDER BY 1`, prefix, before.Unix())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (c *Cell) dropNamed(ctx context.Context, name string) error {
	_, err := c.Admin.Exec(ctx,
		"DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	return err
}

func (c *Cell) has(ctx context.Context, database string) (bool, error) {
	var there bool
	err := c.Admin.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, database).Scan(&there)
	if err != nil {
		return false, fmt.Errorf("asking cell %s: %w", c.Name, err)
	}
	return there, nil
}

// freeze makes the database refuse writes, and ends what is under way.
func (c *Cell) freeze(ctx context.Context, id uuid.UUID) error {
	name := provision.DatabaseName(id)
	if _, err := c.Admin.Exec(ctx, fmt.Sprintf(
		`ALTER DATABASE %s SET default_transaction_read_only = on`,
		pgx.Identifier{name}.Sanitize())); err != nil {
		return err
	}
	return c.disconnect(ctx, name)
}

// disconnect ends the connections that a database has now, and waits until they are gone. New ones may come.
// Those without a user are of Postgres itself, such as autovacuum: only a superuser may end them, and they
// stop nothing here.
func (c *Cell) disconnect(ctx context.Context, database string) error {
	rows, err := c.Admin.Query(ctx,
		`SELECT pid FROM pg_stat_activity
		 WHERE datname = $1 AND pid <> pg_backend_pid() AND usename IS NOT NULL`, database)
	if err != nil {
		return err
	}
	pids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return err
	}
	for range 100 {
		var left int
		if err := c.Admin.QueryRow(ctx, `
			SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
			WHERE datname = $1 AND pid = ANY($2)`, database, pids).Scan(&left); err != nil {
			return err
		}
		if left == 0 {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("connections to %s do not end", database)
}

// pipe copies everything of one database into an empty one.
func pipe(ctx context.Context, from, into string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var said [2]tail
	dump, err := program(ctx, &said[0], from, "pg_dump", "--format=custom", "--compress=0",
		"--no-owner", "--no-privileges")
	if err != nil {
		return err
	}
	restore, err := program(ctx, &said[1], into, "pg_restore", "--exit-on-error",
		"--single-transaction", "--no-owner", "--no-privileges")
	if err != nil {
		return err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	dump.Stdout, restore.Stdin = writer, reader
	err = restore.Start()
	reader.Close() //nolint:errcheck // The program has its own.
	if err != nil {
		writer.Close() //nolint:errcheck
		return err
	}
	dumped := dump.Run()
	writer.Close() //nolint:errcheck
	if dumped != nil {
		// What came so far looks whole to pg_restore when it is cut at a good place.
		cancel()
	}
	restored := restore.Wait()
	if dumped != nil {
		return fmt.Errorf("pg_dump: %w: %s", dumped, said[0])
	}
	if restored != nil {
		return fmt.Errorf("pg_restore: %w: %s", restored, said[1])
	}
	return nil
}

// program runs a tool of Postgres on a database. The password goes through the environment, as everybody on the
// machine can see arguments.
func program(ctx context.Context, said *tail, dsn, name string, args ...string) (*exec.Cmd, error) {
	address, password, err := forTools(dsn)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, name, append(args, "--dbname="+address)...)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+password)
	cmd.Stderr = said
	return cmd, nil
}

// forTools takes out of a connection string what only the Go driver knows, and the password.
func forTools(dsn string) (address, password string, err error) {
	u, err := url.Parse(dsn)
	if err != nil || !strings.HasPrefix(u.Scheme, "postgres") {
		// The error of url.Parse has the whole string with the password.
		return "", "", errors.New(
			"a cell needs a DSN template that starts with postgres://, to move a tenant",
		)
	}
	if u.User != nil {
		password, _ = u.User.Password()
		u.User = url.User(u.User.Username())
	}
	query := u.Query()
	for key := range query {
		if strings.HasPrefix(key, "pool_") || slices.Contains([]string{
			"default_query_exec_mode", "statement_cache_capacity", "description_cache_capacity",
		}, key) {
			query.Del(key)
		}
	}
	u.RawQuery = query.Encode()
	return u.String(), password, nil
}

// tail keeps the end of what a program says.
type tail struct{ text []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.text = append(t.text, p...)
	t.text = t.text[max(0, len(t.text)-2000):]
	return len(p), nil
}

func (t tail) String() string { return strings.TrimSpace(string(t.text)) }

// same compares the tables of two databases and how many rows each has.
func same(ctx context.Context, from, into string) error {
	was, err := rowsOf(ctx, from)
	if err != nil {
		return fmt.Errorf("counting the old rows: %w", err)
	}
	is, err := rowsOf(ctx, into)
	if err != nil {
		return fmt.Errorf("counting the new rows: %w", err)
	}
	if len(was) != len(is) {
		return fmt.Errorf("the copy has %d tables and not %d", len(is), len(was))
	}
	for table, rows := range was {
		if got, ok := is[table]; !ok || got != rows {
			return fmt.Errorf("the copy has %d rows in %s and not %d", got, table, rows)
		}
	}
	return nil
}

func rowsOf(ctx context.Context, dsn string) (map[string]int64, error) {
	// Parsed as that of a pool, as a plain connection would send pool_max_conns to the server.
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, config.ConnConfig)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.WithoutCancel(ctx)) //nolint:errcheck
	// A partitioned table has the rows of its partitions, which are in the list themselves.
	rows, err := conn.Query(ctx, `
		SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'r' AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'`)
	if err != nil {
		return nil, err
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(tables))
	for _, table := range tables {
		var count int64
		if err := conn.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			return nil, err
		}
		out[table] = count
	}
	return out, nil
}
