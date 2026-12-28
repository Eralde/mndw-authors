// Command mndw-authors-builder is the build worker of the authors' service. It runs as its own Unix user, takes jobs
// from the service over a Unix socket, and runs every step that touches an author's data in a rootless podman
// container.
//
// With the word "relay" it is the helper that runs inside such a container: see internal/builder/egress.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/eralde/mndw-authors/internal/builder"
	"github.com/eralde/mndw-authors/internal/builder/egress"
	"github.com/eralde/mndw-authors/internal/config"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "relay" {
		os.Exit(runRelay(os.Args[2:], os.Stderr))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	context.AfterFunc(ctx, stop)

	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)

	stop()
	os.Exit(code)
}

func runRelay(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)

	fs.SetOutput(stderr)

	listen := fs.String("listen", "127.0.0.1:3128", "loopback address to listen on")
	socket := fs.String("socket", "", "Unix socket of the egress proxy")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *socket == "" {
		_, _ = fmt.Fprintln(stderr, "relay: --socket is required")

		return 2
	}

	return egress.Relay(*listen, *socket, fs.Args(), stderr)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mndw-authors-builder", flag.ContinueOnError)

	fs.SetOutput(stderr)

	socket := fs.String("socket", config.DefaultJobsSocket, "Unix socket of the service")
	secrets := fs.String("secrets", "", "file with BUILDER_TOKEN (KEY=VALUE, mode 0600, nothing else in it)")
	workDir := fs.String("work-dir", "", "folder for job files and scripts (required)")
	socketDir := fs.String("socket-dir", "", "folder for the egress sockets (short path); default: the work folder")
	image := fs.String("image", "", "container image of every stage (required; it is never pulled)")
	podman := fs.String("podman", "podman", "podman program")
	user := fs.String("user", "1000:1000", "numeric user inside the containers")
	poll := fs.Duration("poll", 2*time.Second, "time between asks when no job waits")
	once := fs.Bool("once", false, "stop after the first job")
	dev := fs.Bool("dev", false, "development: take file:// sources and use the fixed development token")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}

	if *workDir == "" || *image == "" {
		_, _ = fmt.Fprintln(stderr, "mndw-authors-builder: --work-dir and --image are required")

		return 2
	}

	token, err := loadToken(*dev, *secrets)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "mndw-authors-builder: %v\n", err)

		return 2
	}

	logger := slog.New(slog.NewTextHandler(stderr, nil))

	// podman is started in the work folder, so every path it is given must not depend on where the builder started.
	absWork, err := filepath.Abs(*workDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "mndw-authors-builder: %v\n", err)

		return 1
	}

	*workDir = absWork

	b, err := builder.New(builder.Options{
		WorkDir:   *workDir,
		SocketDir: *socketDir,
		Image:     *image,
		User:      *user,
		Dev:       *dev,
		Runner:    &builder.PodmanRunner{Binary: *podman, Dir: *workDir},
		Logger:    logger,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "mndw-authors-builder: %v\n", err)

		return 1
	}

	defer func() { _ = b.Close() }()

	worker, err := builder.NewWorker(builder.WorkerOptions{
		Client:  builder.NewClient(*socket, token.Reveal()),
		Builder: b,
		Logger:  logger,
		Poll:    *poll,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "mndw-authors-builder: %v\n", err)

		return 1
	}

	if *dev {
		logger.Warn("development mode: file:// sources are allowed")
	}

	if *once {
		for ctx.Err() == nil {
			worked, runErr := worker.RunOnce(ctx)

			if runErr != nil {
				logger.Error("a call to the service failed", "err", runErr)
			}

			if worked {
				return 0
			}

			select {
			case <-ctx.Done():
			case <-time.After(*poll):
			}
		}

		return 0
	}

	worker.Run(ctx)

	_, _ = fmt.Fprintln(stdout, "stopped")

	return 0
}

// loadToken is the fixed token in development and the secrets file otherwise; development refuses a file, so a
// copied command line cannot turn it on by accident.
func loadToken(dev bool, secretsFile string) (config.Secret, error) {
	if dev {
		if secretsFile != "" {
			return config.Secret{}, errors.New("--dev uses its fixed token; remove --secrets")
		}

		return config.NewSecret(config.DevBuilderToken), nil
	}

	if secretsFile == "" {
		return config.Secret{}, errors.New("--secrets is required without --dev")
	}

	return config.LoadBuilderToken(secretsFile)
}
