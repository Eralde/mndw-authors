// Command mndw-authors is the authors' service for the mndw plugin repository.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/eralde/mndw-authors/internal/accounts"
	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/plugins"
	"github.com/eralde/mndw-authors/internal/review"
	"github.com/eralde/mndw-authors/internal/store"
	"github.com/eralde/mndw-authors/internal/web"
)

const (
	// shutdownTimeout is how long a stopping service waits for running requests before it cuts them.
	shutdownTimeout = 20 * time.Second
	// maxBodyBytes caps a request body: forms are small and this service takes no uploads.
	maxBodyBytes int64 = 1 << 20
	// settleEvery is how often the service looks for builds that ended without anyone asking (a build server that
	// vanished, a job that ended while the service was down): it closes their submissions and sends the letters.
	settleEvery = 15 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	// Once the first signal arrived, give the signals back to the system: a second one ends the process at once
	// instead of waiting for the shutdown time.
	context.AfterFunc(ctx, stop)

	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil)

	stop()
	os.Exit(code)
}

// run starts the service and returns the exit code once ctx ends and everything is stopped. ready, when set, is
// called with the address the server listens on, after the listener is open.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, ready func(addr string)) int {
	if commandAt := commandStart(args); commandAt >= 0 {
		settings, err := config.Load(args[:commandAt])
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "mndw-authors: configuration: %s\n", strings.ReplaceAll(err.Error(), "\n", "; "))

			return 2
		}

		return runOperatorCommand(ctx, settings, args[commandAt:], os.Stdin, stdout, stderr)
	}

	settings, err := config.Load(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprint(stdout, config.Usage())

		return 0
	}

	if err != nil {
		_, _ = fmt.Fprintf(stderr, "mndw-authors: %v\n", err)

		return 2
	}

	logger := slog.New(slog.NewTextHandler(stderr, nil))

	if err := serve(ctx, settings, logger, ready); err != nil {
		logger.Error("the service stopped with an error", "err", err)

		return 1
	}

	return 0
}

func serve(ctx context.Context, settings config.Settings, logger *slog.Logger, ready func(addr string)) error {
	dataDir := settings.DataDir

	if dataDir == "" {
		// Only --dev gets here: config.Load refuses a missing data folder otherwise.
		tmp, err := os.MkdirTemp("", "mndw-authors-dev-")
		if err != nil {
			return fmt.Errorf("create the temporary data folder: %w", err)
		}

		defer func() { _ = os.RemoveAll(tmp) }()

		dataDir = tmp
	}

	if settings.Dev {
		logger.Warn("development mode: plain http, letters are written to files, the database is not kept unless --data-dir is set")
	}

	sender, err := prepareSender(settings, dataDir, logger)
	if err != nil {
		return err
	}

	catalog, err := i18n.Load()
	if err != nil {
		return err
	}

	db, err := store.Open(ctx, filepath.Join(dataDir, config.DatabaseFile))
	if err != nil {
		return err
	}

	totpKey, err := settings.AdminTOTPKeyBytes()
	if err != nil {
		_ = db.Close()

		return err
	}

	// The database closes last: after the server has stopped taking and finishing requests.
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			logger.Error("close the database", "err", closeErr)
		}
	}()

	accountService, err := accounts.New(accounts.Options{
		Store:      db,
		Clock:      clock.System{},
		Logger:     logger,
		Sender:     sender,
		Catalog:    catalog,
		BaseURL:    settings.BaseURL,
		SignupOpen: settings.SignupOpen,
		TOTPKey:    totpKey,
		Dev:        settings.Dev,
	})
	if err != nil {
		return err
	}

	site, err := web.New(web.Config{
		Logger:         logger,
		Catalog:        catalog,
		Database:       db,
		MaxBodyBytes:   maxBodyBytes,
		LocalOnly:      settings.Dev,
		ResolveAccount: accountService.ResolveAccount,
	})
	if err != nil {
		return err
	}

	accountService.Register(site)

	jobService, err := newJobs(settings, db, dataDir, logger)
	if err != nil {
		return err
	}

	pluginSettings := pluginOptions(settings, db, logger)

	pluginSettings.Jobs = jobService
	pluginSettings.Catalog = catalog
	pluginSettings.Letters = accountService.SendLetter

	pluginService, err := plugins.New(pluginSettings)
	if err != nil {
		return err
	}

	pluginService.Register(site)

	reviewService, err := review.New(review.Options{
		Store:   db,
		Clock:   clock.System{},
		Logger:  logger,
		Jobs:    jobService,
		Plugins: pluginService,
	})
	if err != nil {
		return err
	}

	reviewService.Register(site)

	jobsCtx, stopJobs := context.WithCancel(ctx)

	jobsStopped, err := serveJobs(jobsCtx, settings, jobService, dataDir, logger)
	if err != nil {
		stopJobs()

		return err
	}

	// The builder socket stops before the database closes, whichever way this function ends.
	defer func() {
		stopJobs()

		<-jobsStopped
	}()

	ln, err := net.Listen("tcp", settings.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	settleCtx, stopSettle := context.WithCancel(ctx)

	settled := make(chan struct{})

	go func() {
		defer close(settled)

		pluginService.RunSettle(settleCtx, settleEvery)
	}()

	// The settling stops before the letters are waited for and before the database closes, whichever way this ends.
	defer func() {
		stopSettle()

		<-settled
	}()

	logger.Info("listening", "addr", ln.Addr().String(), "base_url", settings.BaseURL)

	if ready != nil {
		ready(ln.Addr().String())
	}

	err = web.Serve(ctx, ln, site.Handler(), web.ServeOptions{
		Logger:          logger,
		ShutdownTimeout: shutdownTimeout,
	})

	// No letter is started after this point.
	stopSettle()

	<-settled

	// Letters that go out after an answer (password resets, notices) finish before the database closes; ctx has ended
	// by now, so they get a time of their own.
	lettersCtx, cancelLetters := context.WithTimeout(context.Background(), shutdownTimeout)

	defer cancelLetters()

	if waitErr := accountService.Wait(lettersCtx); waitErr != nil {
		logger.Warn("stopping: some letters were cut", "err", waitErr)
	}

	if errors.Is(err, web.ErrShutdownTimeout) {
		logger.Warn("stopping: some requests were cut", "err", err)

		return nil
	}

	return err
}

// prepareSender returns the sender of letters: files in development, the mail provider when it is set up, and none
// otherwise. With none, sign-up is closed (the settings refuse it open) and the reset page says it is not available.
func prepareSender(settings config.Settings, dataDir string, logger *slog.Logger) (mail.Sender, error) {
	if settings.MailEnabled() {
		sender, err := mail.NewScaleway(mail.ScalewayOptions{
			From:      settings.MailFrom,
			ProjectID: settings.MailProjectID,
			APIKey:    settings.MailAPIKey,
			Logger:    logger,
		})
		if err != nil {
			return nil, err
		}

		return sender, nil
	}

	if !settings.Dev {
		logger.Warn("no mail provider is set up (mail_project_id and MAIL_API_KEY): no letters are sent, sign-up is closed and password reset is not available")

		return nil, nil
	}

	dir := settings.OutboxDir

	if dir == "" {
		dir = filepath.Join(dataDir, "outbox")
	}

	outbox, err := mail.NewOutbox(dir, settings.MailFrom, clock.System{})
	if err != nil {
		return nil, err
	}

	logger.Info("letters are written to files", "dir", outbox.Dir())

	return outbox, nil
}

// pluginOptions is what the plugin pages take from the settings.
func pluginOptions(settings config.Settings, db *store.Store, logger *slog.Logger) plugins.Options {
	return plugins.Options{
		Store:               db,
		Clock:               clock.System{},
		Logger:              logger,
		ReservedPluginNames: settings.ReservedPluginNames,
		BuildsEnabled:       settings.BuilderToken.IsSet(),
		SubmissionsPerDay:   settings.SubmissionsPerDay,
		BaseURL:             settings.BaseURL,
	}
}
