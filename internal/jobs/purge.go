package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// DeleteIn removes jobs, and the archive rows that go with them, inside a transaction of the caller. A job that runs
// goes with its row: the builder's next call finds no lease and stops. A job that another one names as its previous
// snapshot is let go of first, so the delete cannot stop on that reference.
func DeleteIn(ctx context.Context, tx *sql.Tx, ids []int64) error {
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE build_jobs SET previous_job_id = NULL WHERE previous_job_id = ?", id); err != nil {
			return fmt.Errorf("jobs: let go of a previous snapshot: %w", err)
		}

		if _, err := tx.ExecContext(ctx, "DELETE FROM build_jobs WHERE id = ?", id); err != nil {
			return fmt.Errorf("jobs: delete a job: %w", err)
		}
	}

	return nil
}

// RemoveFiles removes the folders of deleted jobs from the jobs folder dir. It runs after the transaction that deleted
// the rows committed, so nothing can write into a folder any more: every write goes through a lease, and the lease is
// gone with the row. A folder that cannot be removed does not stop the others; the error names every folder left.
func RemoveFiles(dir string, ids []int64) error {
	var failed []error

	for _, id := range ids {
		if err := os.RemoveAll(filepath.Join(dir, strconv.FormatInt(id, 10))); err != nil {
			failed = append(failed, fmt.Errorf("jobs: remove the files of job %d: %w", id, err))
		}
	}

	return errors.Join(failed...)
}
