package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/store"
	"github.com/eralde/mndw-authors/internal/web"
)

// jobsFolder is where the files of the jobs live, inside the data folder.
const jobsFolder = "jobs"

func newJobs(settings config.Settings, db *store.Store, dataDir string, logger *slog.Logger) (*jobs.Service, error) {
	return jobs.New(jobs.Options{
		Store:  db,
		Clock:  clock.System{},
		Logger: logger,
		Dir:    filepath.Join(dataDir, jobsFolder),
		// Only a development run takes file:// sources, and --dev is a flag and never a file setting.
		AllowLocal: settings.Dev,
	})
}

// serveJobs opens the builder's socket when a worker token is set and serves it until ctx ends. The channel closes
// when the socket server has stopped; with no token it is already closed and nothing is opened.
func serveJobs(ctx context.Context, settings config.Settings, db *store.Store, dataDir string, logger *slog.Logger) (<-chan struct{}, error) {
	stopped := make(chan struct{})

	if !settings.BuilderToken.IsSet() {
		close(stopped)

		logger.Warn("no BUILDER_TOKEN: the builder socket is not opened and no build runs")

		return stopped, nil
	}

	service, err := newJobs(settings, db, dataDir, logger)
	if err != nil {
		return nil, err
	}

	// Only the server clears the uploads of a stopped run: the operator commands make a queue too and must not.
	if err = service.ClearUploads(); err != nil {
		return nil, err
	}

	api, err := jobs.NewAPI(service, settings.BuilderToken.Reveal(), logger)
	if err != nil {
		return nil, err
	}

	socket := settings.JobsSocket

	if socket == "" {
		socket = filepath.Join(dataDir, "jobs.sock")
	}

	ln, err := jobs.Listen(socket, settings.JobsSocketGroup)
	if err != nil {
		return nil, err
	}

	logger.Info("builder socket", "path", socket)

	go func() {
		defer close(stopped)

		err := web.Serve(ctx, ln, api.Handler(), web.ServeOptions{Logger: logger, ShutdownTimeout: shutdownTimeout})
		if err != nil && !errors.Is(err, web.ErrShutdownTimeout) {
			logger.Error("the builder socket stopped with an error", "err", err)
		}
	}()

	return stopped, nil
}

// runJobCommand is "job enqueue <address> <tag> [folder]" and "job show <number>": the way to put a build in the
// queue and read it before the submission pages exist. It uses the existing database and never starts a server.
func runJobCommand(ctx context.Context, settings config.Settings, args []string, stdout, stderr io.Writer) int {
	if settings.DataDir == "" {
		return commandFailure(stderr, "job", 0, "--data-dir is required; commands never create a database")
	}

	fs := flag.NewFlagSet("job", flag.ContinueOnError)

	fs.SetOutput(io.Discard)

	previous := fs.Int64("previous", 0, "number of the job whose snapshot is the previous approved version")

	rest := args[2:]

	if err := fs.Parse(rest); err != nil {
		return commandFailure(stderr, "job "+args[1], 0, err.Error())
	}

	rest = fs.Args()

	db, err := store.OpenExisting(ctx, filepath.Join(settings.DataDir, config.DatabaseFile))
	if err != nil {
		return commandFailure(stderr, "job "+args[1], 0, err.Error())
	}

	defer func() { _ = db.Close() }()

	service, err := newJobs(settings, db, settings.DataDir, slog.New(slog.DiscardHandler))
	if err != nil {
		return commandFailure(stderr, "job "+args[1], 0, err.Error())
	}

	switch args[1] {
	case "enqueue":
		if len(rest) < 2 || len(rest) > 3 {
			return commandFailure(stderr, "job enqueue", 0, "expected an address, a tag and an optional folder")
		}

		folder := ""

		if len(rest) == 3 {
			folder = rest[2]
		}

		id, enqueueErr := service.Enqueue(ctx, jobs.Request{SourceURL: rest[0], Tag: rest[1], Folder: folder, PreviousJobID: *previous})

		if enqueueErr != nil {
			return commandFailure(stderr, "job enqueue", 0, enqueueErr.Error())
		}

		_, _ = fmt.Fprintf(stdout, "%d\n", id)
	case "show":
		if len(rest) != 1 {
			return commandFailure(stderr, "job show", 0, "expected a job number")
		}

		id, convErr := strconv.ParseInt(rest[0], 10, 64)

		if convErr != nil {
			return commandFailure(stderr, "job show", 0, "the job number is not a number")
		}

		job, getErr := service.Get(ctx, id)

		if getErr != nil {
			return commandFailure(stderr, "job show", 0, getErr.Error())
		}

		archives, archivesErr := service.Archives(ctx, id)

		if archivesErr != nil {
			return commandFailure(stderr, "job show", 0, archivesErr.Error())
		}

		_, _ = fmt.Fprintf(stdout, "state=%s stage=%s attempts=%d commit=%s code=%s snapshot=%d sha256=%s diffed=%t patch=%d patch_truncated=%t locks=%d locks_truncated=%t log=%d plugin=%s version=%s archives=%d\n",
			job.State, job.Stage, job.Attempts, job.Commit, job.ErrorCode, job.SnapshotSize, job.SnapshotSHA256, job.Diffed,
			job.PatchSize, job.PatchTruncated, job.LockSize, job.LockTruncated, job.LogSize, job.PluginName, job.PluginVersion,
			len(archives))
	default:
		return commandFailure(stderr, "job", 0, "unknown command")
	}

	return 0
}
