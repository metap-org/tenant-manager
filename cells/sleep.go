package cells

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/metap-org/metap/pkg/kit/standard"

	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/provision"
	"github.com/metap-org/tenant-manager/registry"
)

const (
	// dumpKey and sumKey are among the files of the tenant, so they go with them when it is deleted.
	dumpKey = "sleep/database.dump"
	sumKey  = "sleep/database.sha256"

	// sleepTogether is how many tenants close at a time. They share one Wait.
	sleepTogether = 100
	// dumpsAtOnce and wakesAtOnce are for the server of the databases, which also has the tenants that are awake.
	dumpsAtOnce = 2
	wakesAtOnce = 4

	// SleeperConnections is how many connections Cells.Pool must allow. Each tenant that sleeps or wakes has one for its
	// lock and needs another one, and one listens. With fewer they would wait for each other for ever.
	SleeperConnections = 2*(dumpsAtOnce+wakesAtOnce) + 3
)

// Storage is where the databases sleep (metap's s3store).
type Storage interface {
	Get(ctx context.Context, tenantID uuid.UUID, key string) ([]byte, bool, error)
	Put(ctx context.Context, tenantID uuid.UUID, key string, data []byte, contentType string) error
	Delete(ctx context.Context, tenantID uuid.UUID, key string) error
	Open(ctx context.Context, tenantID uuid.UUID, key string) (io.ReadCloser, int64, bool, error)
	PutStream(
		ctx context.Context,
		tenantID uuid.UUID,
		key string,
		body io.Reader,
		contentType string,
	) error
}

// Sleeper puts the database of a tenant that nobody uses into the storage, and brings it back when somebody
// comes. The product needs a registry of this version, which asks for that (registry.Wake).
type Sleeper struct {
	*Cells
	Storage Storage
	// Idle is how long nobody used a tenant that goes to sleep. 0 = none does, and those that sleep still wake up.
	Idle time.Duration
	// MaxBytes is the largest database that sleeps. Somebody waits while it comes back.
	MaxBytes int64
	// Measures, if set, counts what happens.
	Measures *SleeperMeasures
}

// SleepIdle puts the tenants to sleep that nobody used for Idle, and returns how many. One that fails stays awake
// and does not stop the others.
func (s *Sleeper) SleepIdle(ctx context.Context, now time.Time) (int, error) {
	if s.Idle <= 0 {
		return 0, nil
	}
	for i := range s.All {
		// One whose tools do not fit could not come back.
		if err := fits(ctx, &s.All[i], &s.All[i]); err != nil {
			return 0, err
		}
	}
	before := now.Add(-s.Idle)
	rows, err := s.Pool.Query(ctx, fmt.Sprintf(
		`SELECT id FROM %s WHERE NOT deleted AND %q = $1 AND coalesce(%q, '') = '' AND coalesce(%q, '') IN ('', $2)
			AND coalesce(%q, created_at) < $3 ORDER BY id`,
		entities.TableName,
		entities.FieldState,
		entities.FieldMovingTo,
		entities.FieldSleep,
		entities.FieldUsedAt,
	), entities.StateActive, entities.SleepClosing, before)
	if err != nil {
		return 0, fmt.Errorf("listing the tenants: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, fmt.Errorf("listing the tenants: %w", err)
	}
	var (
		slept  int
		failed []error
		closed []uuid.UUID
	)
	flush := func() {
		n, err := s.store(ctx, closed, before)
		slept += n
		if err != nil {
			failed = append(failed, err)
		}
		closed = nil
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		closes, err := s.close(ctx, id, before)
		if err != nil && !errors.Is(err, ErrBusy) {
			failed = append(failed, fmt.Errorf("tenant %s: %w", id, err))
		}
		if closes {
			closed = append(closed, id)
		}
		if len(closed) == sleepTogether {
			flush()
		}
	}
	flush()
	return slept, errors.Join(append(failed, s.clear(ctx))...)
}

// clear drops the databases that were left when their tenants went to sleep.
func (s *Sleeper) clear(ctx context.Context) error {
	rows, err := s.Pool.Query(ctx, fmt.Sprintf(`SELECT id FROM %s WHERE NOT deleted AND %q = $1`,
		entities.TableName, entities.FieldSleep), entities.SleepAsleep)
	if err != nil {
		return err
	}
	asleep, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	there, err := s.Existing(ctx)
	if err != nil {
		return err
	}
	slices.SortFunc(asleep, compare)
	var failed []error
	for _, id := range there {
		if _, sleeps := slices.BinarySearchFunc(asleep, id, compare); !sleeps {
			continue
		}
		err := s.alone(ctx, id, func() error {
			at, err := s.row(ctx, id)
			if err != nil || at.sleep != entities.SleepAsleep {
				return err
			}
			cell, err := s.named(at.cell)
			if err != nil {
				return err
			}
			return cell.Drop(ctx, id)
		})
		if err != nil && !errors.Is(err, ErrBusy) {
			failed = append(failed, fmt.Errorf("tenant %s: %w", id, err))
		}
	}
	return errors.Join(failed...)
}

func compare(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }

// close says that a tenant is about to sleep, if nobody used it since before.
func (s *Sleeper) close(
	ctx context.Context,
	id uuid.UUID,
	before time.Time,
) (closes bool, err error) {
	err = s.alone(ctx, id, func() error {
		at, err := s.row(ctx, id)
		if err != nil || at.state != entities.StateActive || at.movingTo != "" {
			return err
		}
		cell, err := s.named(at.cell)
		if err != nil {
			return err
		}
		if at.sleep == entities.SleepClosing {
			closes = true
			return nil
		}
		if at.sleep != "" {
			return nil
		}
		used, may, err := s.idle(ctx, cell, id, before)
		if err != nil {
			return err
		}
		if _, err := s.Pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %q = $2 WHERE id = $1`,
			entities.TableName, entities.FieldUsedAt), id, used); err != nil {
			return err
		}
		if !may {
			return nil
		}
		closes = true
		return s.set(ctx, id, entities.FieldSleep, entities.SleepClosing)
	})
	return closes && err == nil, err
}

// idle looks into the database of a tenant when somebody used it last, and whether it may sleep now.
func (s *Sleeper) idle(
	ctx context.Context, cell *Cell, id uuid.UUID, before time.Time,
) (used time.Time, may bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := cell.connect(ctx, provision.DatabaseName(id))
	if err != nil {
		return used, false, err
	}
	defer conn.Close(context.WithoutCancel(ctx)) //nolint:errcheck
	var (
		size    int64
		waiting bool
	)
	// Every change of a record is in the history, also one that no person made, such as an order in a shop.
	if err := conn.QueryRow(ctx, `
		SELECT greatest(
				(SELECT max(last_seen_at) FROM meta_sessions),
				(SELECT max(last_used_at) FROM meta_api_keys),
				(SELECT max(occurred_at) FROM meta_audit_trail_entries),
				(SELECT max(created_at) FROM meta_outbox_events),
				'2000-01-01'),
			pg_database_size(current_database()),
			EXISTS (SELECT 1 FROM meta_outbox_events WHERE published_at IS NULL)`).
		Scan(&used, &size, &waiting); err != nil {
		return used, false, fmt.Errorf("looking when it was used: %w", err)
	}
	if !used.Before(before) || waiting || s.MaxBytes > 0 && size > s.MaxBytes {
		return used, false, nil
	}
	if s.JobsDatabase == "" {
		return used, true, nil
	}
	queue, err := cell.connect(ctx, s.JobsDatabase)
	if err != nil {
		return used, false, err
	}
	defer queue.Close(context.WithoutCancel(ctx)) //nolint:errcheck
	err = queue.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM meta_queue_jobs WHERE tenant_id = $1 AND status IN ('queued', 'running'))`, id).Scan(&waiting)
	return used, !waiting, err
}

// store takes tenants that close to the storage, once every service knows that they close.
func (s *Sleeper) store(ctx context.Context, ids []uuid.UUID, before time.Time) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	select {
	case <-ctx.Done():
	case <-time.After(s.Wait):
	}
	var group errgroup.Group
	group.SetLimit(dumpsAtOnce)
	slept, failed := make([]bool, len(ids)), make([]error, len(ids))
	for i, id := range ids {
		group.Go(func() error {
			err := s.alone(ctx, id, func() (err error) {
				slept[i], err = s.sleep(ctx, id, before)
				return err
			})
			if err != nil && !errors.Is(err, ErrBusy) {
				failed[i] = fmt.Errorf("tenant %s: %w", id, err)
			}
			return nil
		})
	}
	_ = group.Wait()
	n := 0
	for _, did := range slept {
		if did {
			n++
		}
	}
	return n, errors.Join(failed...)
}

func (s *Sleeper) sleep(ctx context.Context, id uuid.UUID, before time.Time) (bool, error) {
	at, err := s.row(ctx, id)
	if err != nil || at.sleep != entities.SleepClosing {
		// Somebody came meanwhile.
		return false, err
	}
	cell, err := s.named(at.cell)
	if err != nil {
		return false, err
	}
	err = cell.freeze(ctx, id)
	may := false
	if err == nil {
		// A service that did not know yet may have written.
		_, may, err = s.idle(ctx, cell, id, before)
	}
	if err == nil && may {
		err = s.dump(ctx, cell, id)
	}
	if err != nil || !may {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		return false, errors.Join(err, s.open(clean, cell, id))
	}
	// The storage counts from here on.
	if err := s.set(ctx, id, entities.FieldSleep, entities.SleepAsleep); err != nil {
		return false, err
	}
	if err := cell.Drop(ctx, id); err != nil {
		slog.Warn(
			"the database of a tenant that sleeps is left",
			"tenant_id",
			id,
			standard.LogError,
			err,
		)
	}
	return true, nil
}

// open serves a tenant again whose database is still there.
func (s *Sleeper) open(ctx context.Context, cell *Cell, id uuid.UUID) error {
	name := provision.DatabaseName(id)
	var frozen bool
	if err := cell.Admin.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase
			WHERE d.datname = $1 AND s.setrole = 0 AND 'default_transaction_read_only=on' = ANY(s.setconfig))`,
		name).Scan(&frozen); err != nil {
		return err
	}
	if frozen {
		if _, err := cell.Admin.Exec(
			ctx,
			fmt.Sprintf(`ALTER DATABASE %s RESET default_transaction_read_only`,
				pgx.Identifier{name}.Sanitize()),
		); err != nil {
			return fmt.Errorf("allowing writes again: %w", err)
		}
		if err := cell.disconnect(ctx, name); err != nil {
			return err
		}
	}
	// Nobody migrates a tenant that closes.
	if err := cell.Upgrade(ctx, id); err != nil {
		return err
	}
	return s.awake(ctx, id)
}

func (s *Sleeper) awake(ctx context.Context, id uuid.UUID) error {
	_, err := s.Pool.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET %q = NULL, %q = now(), updated_at = now(), version = version + 1 WHERE id = $1`,
		entities.TableName,
		entities.FieldSleep,
		entities.FieldUsedAt,
	), id)
	return err
}

// dump writes the database to the storage, and reads it back to see that it is there.
func (s *Sleeper) dump(ctx context.Context, cell *Cell, id uuid.UUID) error {
	address, err := cell.DSN(provision.DatabaseName(id))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var said tail
	program, err := program(ctx, &said, address, "pg_dump", "--format=custom", "--compress=6",
		"--no-owner", "--no-privileges")
	if err != nil {
		return err
	}
	reader, writer := io.Pipe()
	program.Stdout = writer
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		// The storage keeps nothing of a stream that fails.
		if err := program.Run(); err != nil {
			writer.CloseWithError(fmt.Errorf("pg_dump: %w: %s", err, said))
			return
		}
		writer.Close() //nolint:errcheck // It cannot fail.
	}()
	sum := sha256.New()
	err = s.Storage.PutStream(
		ctx,
		id,
		dumpKey,
		io.TeeReader(reader, sum),
		"application/octet-stream",
	)
	reader.CloseWithError(err)
	<-ended
	if err != nil {
		return fmt.Errorf("writing the database to the storage: %w", err)
	}
	want := hex.EncodeToString(sum.Sum(nil))
	if err := s.Storage.Put(ctx, id, sumKey, []byte(want), "text/plain"); err != nil {
		return fmt.Errorf("writing the database to the storage: %w", err)
	}
	body, _, found, err := s.Storage.Open(ctx, id, dumpKey)
	if err != nil || !found {
		return errors.Join(errors.New("the storage does not have what it took"), err)
	}
	defer body.Close() //nolint:errcheck
	sum.Reset()
	if _, err := io.Copy(sum, body); err != nil {
		return fmt.Errorf("reading the database in the storage: %w", err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != want {
		return errors.New("the storage has something else than it was given")
	}
	return nil
}

// WakeUp brings the database of a tenant back. For one that is awake it does nothing.
func (s *Sleeper) WakeUp(ctx context.Context, id uuid.UUID) error {
	return s.alone(ctx, id, func() error {
		at, err := s.row(ctx, id)
		if err != nil || at.sleep == "" {
			return err
		}
		cell, err := s.named(at.cell)
		if err != nil {
			return err
		}
		if at.sleep == entities.SleepClosing {
			return s.open(ctx, cell, id)
		}
		if err := s.set(ctx, id, entities.FieldSleep, entities.SleepWaking); err != nil {
			return err
		}
		if err := s.restore(ctx, cell, id); err != nil {
			return err
		}
		if err := s.awake(ctx, id); err != nil {
			return err
		}
		for _, key := range []string{dumpKey, sumKey} {
			if err := s.Storage.Delete(ctx, id, key); err != nil {
				slog.Warn(
					"the copy of a tenant that woke up is left",
					"tenant_id",
					id,
					standard.LogError,
					err,
				)
			}
		}
		return nil
	})
}

func (s *Sleeper) restore(ctx context.Context, cell *Cell, id uuid.UUID) error {
	want, found, err := s.Storage.Get(ctx, id, sumKey)
	if err != nil || !found {
		return errors.Join(errors.New("the storage does not have the database"), err)
	}
	body, _, found, err := s.Storage.Open(ctx, id, dumpKey)
	if err != nil || !found {
		return errors.Join(errors.New("the storage does not have the database"), err)
	}
	defer body.Close() //nolint:errcheck
	// What is there is from a try that did not end, or from before it slept.
	if err := cell.Drop(ctx, id); err != nil {
		return err
	}
	name := provision.DatabaseName(id)
	if _, err := cell.Admin.Exec(
		ctx,
		"CREATE DATABASE "+pgx.Identifier{name}.Sanitize(),
	); err != nil {
		return fmt.Errorf("creating the database: %w", err)
	}
	address, err := cell.DSN(name)
	if err != nil {
		return err
	}
	var said tail
	program, err := program(
		ctx,
		&said,
		address,
		"pg_restore",
		"--exit-on-error",
		"--single-transaction",
		"--no-owner",
		"--no-privileges",
	)
	if err != nil {
		return err
	}
	sum := sha256.New()
	file := io.TeeReader(body, sum)
	program.Stdin = file
	if err := program.Run(); err != nil {
		return fmt.Errorf("pg_restore: %w: %s", err, said)
	}
	// pg_restore may stop before the end of the file.
	if _, err := io.Copy(io.Discard, file); err != nil {
		return fmt.Errorf("reading the database in the storage: %w", err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != strings.TrimSpace(string(want)) {
		return errors.New("somebody changed the database in the storage")
	}
	// The product may have a new version since then. This also gives it its rights.
	return cell.Upgrade(ctx, id)
}

// runAgain is how long Run waits when it has lost the database.
const runAgain = 10 * time.Second

// Run wakes tenants when a product asks for it, and puts idle ones to sleep once an hour, until ctx ends. Without the
// database it tries again: who starts programs that end waits longer each time, and a tenant would sleep that long.
func (s *Sleeper) Run(ctx context.Context) error {
	for _, name := range []string{"pg_dump", "pg_restore"} {
		if _, err := exec.LookPath(name); err != nil {
			return err
		}
	}
	for {
		err := s.run(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Error("tenant-manager: the sleeper lost the database", standard.LogError, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(runAgain):
		}
	}
}

func (s *Sleeper) run(ctx context.Context) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer func() {
		// It listens, so it must not go back to the pool.
		_ = conn.Conn().Close(context.WithoutCancel(ctx))
		conn.Release()
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+registry.WakeChannel); err != nil {
		return err
	}
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		for {
			slept, err := s.SleepIdle(ctx, time.Now())
			if err != nil && ctx.Err() == nil {
				slog.Error(
					"tenant-manager: some tenants do not go to sleep",
					standard.LogError,
					err,
				)
			}
			s.Measures.rounds(slept, err, ctx.Err() != nil)
			if slept > 0 {
				slog.Info("tenant-manager: tenants went to sleep", "tenants", slept)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Hour):
			}
		}
	})
	wakes := make(chan uuid.UUID, 1024)
	for range wakesAtOnce {
		group.Go(func() error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case id := <-wakes:
					s.wake(ctx, id)
				}
			}
		})
	}
	group.Go(func() error {
		for {
			asked, err := conn.Conn().WaitForNotification(ctx)
			if err != nil {
				return err
			}
			id, err := uuid.Parse(asked.Payload)
			if err != nil {
				continue
			}
			select {
			case wakes <- id:
			default:
				// Whoever waits asks again.
			}
		}
	})
	return group.Wait()
}

func (s *Sleeper) wake(ctx context.Context, id uuid.UUID) {
	started := time.Now()
	at, err := s.row(ctx, id)
	if err == nil && at.sleep == "" {
		return
	}
	if err == nil {
		err = s.WakeUp(ctx, id)
	}
	switch {
	case errors.Is(err, ErrBusy):
	case err != nil:
		s.Measures.wakeFailed()
		slog.Error(
			"tenant-manager: a tenant does not wake up",
			"tenant_id",
			id,
			standard.LogError,
			err,
		)
	default:
		s.Measures.woke(time.Since(started))
		slog.Info(
			"tenant-manager: a tenant woke up",
			"tenant_id",
			id,
			"took",
			time.Since(started).String(),
		)
	}
}
