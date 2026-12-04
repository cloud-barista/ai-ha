package job

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The functions here act inside a transaction the caller holds, as InsertTx
// does. They are for the HA flows (pkg/framework/ha): a flow moves its own
// record and the jobs of its steps together, so that a framework that stops
// in between leaves neither a step without its job nor a job of a flow that
// has already ended.

// GetTx reads a job and its current attempt inside tx. It returns
// ErrJobNotFound for a job that does not exist.
func GetTx(ctx context.Context, tx pgx.Tx, jobID string) (Job, *Attempt, error) {
	return getJob(ctx, tx, jobID)
}

// lockJobStatusSQL locks a job's row and reads where it stands.
const lockJobStatusSQL = `SELECT status FROM jobs WHERE job_id = $1 FOR UPDATE`

// cancelRunningSQL asks a running job's agent to stop, as RequestCancel does.
// The request reaches the agent on its next progress report.
const cancelRunningSQL = `
UPDATE jobs SET status = 'cancelling', cancel_requested = true
 WHERE job_id = $1 AND status = 'running'`

// CancelTx stops a job of an HA flow that is ending, inside tx, and reports
// whether the job is still in flight: running when asked, or already asked.
//
// The job's row is locked first, and what to do is chosen from what it holds
// then. A job that has not started is ended, as Store.Reject ends it; one
// that is running is asked to stop; one that has ended is left as it is.
// Chosen from an earlier read, a job that started in between would be left
// running without being asked to stop.
func CancelTx(ctx context.Context, tx pgx.Tx, jobID, message string) (bool, error) {
	var status string
	if err := tx.QueryRow(ctx, lockJobStatusSQL, jobID).Scan(&status); err != nil {
		return false, fmt.Errorf("lock job %s: %w", jobID, err)
	}
	switch Status(status) {
	case StatusQueued, StatusClaimed:
		if err := rejectJob(ctx, tx, jobID, message); err != nil {
			return false, fmt.Errorf("reject job %s: %w", jobID, err)
		}
		return false, nil
	case StatusRunning:
		if _, err := tx.Exec(ctx, cancelRunningSQL, jobID); err != nil {
			return false, fmt.Errorf("cancel job %s: %w", jobID, err)
		}
		return true, nil
	case StatusCancelling:
		return true, nil
	default:
		return false, nil
	}
}

// activeSQL selects the jobs of some systems that have not ended. A queued
// job past its expiry counts as ended: no agent can claim it, and the sweeper
// is about to say so.
const activeSQL = `SELECT ` + jobColumns + `
  FROM jobs
 WHERE system_id = ANY($1)
   AND (status IN ('claimed', 'running', 'cancelling')
        OR (status = 'queued' AND expires_at > now()))
 ORDER BY created_at, job_id`

// ActiveTx returns the jobs of systemIDs that have not ended, oldest first,
// inside tx.
func ActiveTx(ctx context.Context, tx pgx.Tx, systemIDs []string) ([]Job, error) {
	rows, err := tx.Query(ctx, activeSQL, systemIDs)
	if err != nil {
		return nil, fmt.Errorf("list unfinished jobs: %w", err)
	}
	jobs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Job, error) {
		return scanJob(row)
	})
	if err != nil {
		return nil, fmt.Errorf("list unfinished jobs: %w", err)
	}
	return jobs, nil
}
