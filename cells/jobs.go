package cells

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// moveJobs takes the jobs of a tenant that did not end from the queue of one cell to that of another. It runs after
// the tenant moved, when the old cell no longer serves it. A job keeps its id, so running this again after a
// failure puts none there twice.
func (c *Cells) moveJobs(ctx context.Context, id uuid.UUID, from, to *Cell) error {
	if c.JobsDatabase == "" {
		return nil
	}
	source, err := from.connect(ctx, c.JobsDatabase)
	if err != nil {
		return err
	}
	defer source.Close(context.WithoutCancel(ctx)) //nolint:errcheck
	tx, err := source.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	rows, err := tx.Query(ctx, `
		DELETE FROM meta_queue_jobs WHERE tenant_id = $1 AND status IN ('queued', 'running')
		RETURNING id, kind, payload, attempts, last_error, created_at,
			CASE status WHEN 'queued' THEN available_at ELSE now() END`, id)
	if err != nil {
		return err
	}
	jobs, err := pgx.CollectRows(
		rows,
		func(row pgx.CollectableRow) ([]any, error) { return row.Values() },
	)
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		return nil
	}
	target, err := to.connect(ctx, c.JobsDatabase)
	if err != nil {
		return err
	}
	defer target.Close(context.WithoutCancel(ctx)) //nolint:errcheck
	batch := &pgx.Batch{}
	for _, job := range jobs {
		batch.Queue(`
			INSERT INTO meta_queue_jobs (id, kind, payload, attempts, last_error, created_at, available_at, tenant_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (id) DO NOTHING`, append(job, id)...)
	}
	// They are there before they go here.
	if err := target.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("adding %d jobs: %w", len(jobs), err)
	}
	return tx.Commit(ctx)
}

// connect opens a connection to another database of the server, with the login of Admin.
func (c *Cell) connect(ctx context.Context, database string) (*pgx.Conn, error) {
	config := c.Admin.Config().ConnConfig.Copy()
	config.Database = database
	return pgx.ConnectConfig(ctx, config)
}
