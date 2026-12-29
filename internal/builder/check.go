package builder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/eralde/mndw-authors/internal/builder/egress"
	"github.com/eralde/mndw-authors/internal/jobs"
)

func (r *jobRun) check(ctx context.Context) error {
	if err := r.rep.Stage(ctx, jobs.StageChecking); err != nil {
		return err
	}

	entryPath := filepath.Join(r.dir, "entry.json")
	entry, err := os.OpenFile(entryPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("builder: create the repository entry: %w", err)
	}

	args := make([]string, 0, len(r.out.Archives))
	mounts := make([]Mount, 0, len(r.out.Archives))

	for _, archive := range r.out.Archives {
		name := jobs.ArchiveName(r.out.PluginName, archive.Target)
		containerPath := "/mndw/in/" + name

		args = append(args, containerPath)
		mounts = append(mounts, Mount{Source: archive.Path, Target: containerPath})
	}

	code, _, runErr := r.execute(ctx, stage{
		name:   "check",
		script: "check.sh",
		args:   args,
		limits: r.b.opts.Limits.Check,
		mounts: mounts,
		stdout: entry,
		maxOut: jobs.MaxEntryBytes,
	})

	if syncErr := entry.Sync(); runErr == nil && syncErr != nil {
		runErr = syncErr
	}

	if closeErr := entry.Close(); runErr == nil && closeErr != nil {
		runErr = closeErr
	}

	if runErr != nil {
		_ = os.Remove(entryPath)

		if errors.Is(runErr, ErrTimeout) {
			return fail(jobs.CodeCheckTimeLimit)
		}

		if errors.Is(runErr, ErrOutputLimit) {
			return fail(jobs.CodeCheckError)
		}

		return fail(jobs.CodeCheckError)
	}

	if err = r.mapExit(code, egress.Stats{}, map[int]jobs.Code{
		exitCheckLockMissing: jobs.CodeCheckLockfileMissing,
		exitCheckInvalid:     jobs.CodeCheckInvalid,
	}, jobs.CodeCheckError); err != nil {
		_ = os.Remove(entryPath)

		return err
	}

	info, err := os.Stat(entryPath)
	if err != nil {
		_ = os.Remove(entryPath)

		return fmt.Errorf("builder: inspect the repository entry: %w", err)
	}

	if info.Size() < 1 || info.Size() > jobs.MaxEntryBytes {
		_ = os.Remove(entryPath)

		return fail(jobs.CodeCheckInvalid)
	}

	r.out.EntryPath = entryPath

	return nil
}
