package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// ErrShutdownTimeout is returned by Serve when requests were still running at the end of the shutdown time and
// were cut.
var ErrShutdownTimeout = errors.New("requests still running at the shutdown time were cut")

// ServeOptions tunes Serve.
type ServeOptions struct {
	Logger *slog.Logger
	// ShutdownTimeout is how long running requests may take after the stop signal.
	ShutdownTimeout time.Duration
}

// Serve runs the HTTP server on a listener until ctx ends, then stops it: no new connections, running requests
// get ShutdownTimeout to finish, then their connections are cut. It returns when no handler is accepting work any
// more, so the caller can close the database after it, last. Requests do not see ctx: the stop signal must not
// cancel the work that is allowed to finish.
func Serve(ctx context.Context, ln net.Listener, h http.Handler, opts ServeOptions) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		ErrorLog:          slog.NewLogLogger(opts.Logger.Handler(), slog.LevelWarn),
	}

	served := make(chan error, 1)

	go func() { served <- srv.Serve(ln) }()

	select {
	case err := <-served:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), opts.ShutdownTimeout)

	defer cancel()

	if err := srv.Shutdown(stopCtx); err != nil {
		_ = srv.Close()

		if serveErr := afterStop(<-served); serveErr != nil {
			return serveErr
		}

		return fmt.Errorf("%w: %w", ErrShutdownTimeout, err)
	}

	return afterStop(<-served)
}

// afterStop turns the result of http.Server.Serve after a stop into an error: http.ErrServerClosed is the normal
// end and is not one.
func afterStop(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}

	return fmt.Errorf("serve: %w", err)
}
