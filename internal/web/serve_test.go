package web_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/web"
)

type running struct {
	url     string
	stop    context.CancelFunc
	result  chan error
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *running) finish() {
	r.once.Do(func() { close(r.release) })
}

// startBlocking serves a handler that waits for release, so a test decides when a request ends.
func startBlocking(t *testing.T, shutdown time.Duration) *running {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	r := &running{
		url:     "http://" + ln.Addr().String(),
		stop:    stop,
		result:  make(chan error, 1),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}

	t.Cleanup(func() {
		stop()
		r.finish()
	})

	h := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		close(r.started)
		<-r.release

		// The stop signal must not cancel a request that is allowed to finish.
		if req.Context().Err() != nil {
			http.Error(w, "canceled", http.StatusInternalServerError)

			return
		}

		_, _ = io.WriteString(w, "finished")
	})

	go func() {
		r.result <- web.Serve(ctx, ln, h, web.ServeOptions{
			Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
			ShutdownTimeout: shutdown,
		})
	}()

	return r
}

func TestStopLetsARunningRequestFinish(t *testing.T) {
	r := startBlocking(t, 5*time.Second)

	got := make(chan string, 1)

	go func() {
		resp, err := http.Get(r.url)
		if err != nil {
			got <- err.Error()

			return
		}

		defer func() { _ = resp.Body.Close() }()

		body, _ := io.ReadAll(resp.Body)
		got <- string(body)
	}()

	<-r.started
	r.stop()

	select {
	case err := <-r.result:
		t.Fatalf("Serve returned while a request was running: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	r.finish()

	if body := <-got; body != "finished" {
		t.Errorf("the running request must finish normally, got %q", body)
	}

	if err := <-r.result; err != nil {
		t.Errorf("a clean stop must return nil, got %v", err)
	}
}

func TestStopCutsARequestAfterTheTimeout(t *testing.T) {
	r := startBlocking(t, 30*time.Millisecond)

	failed := make(chan error, 1)

	go func() {
		resp, err := http.Get(r.url)
		if err == nil {
			_ = resp.Body.Close()
		}

		failed <- err
	}()

	<-r.started
	r.stop()

	if err := <-r.result; !errors.Is(err, web.ErrShutdownTimeout) {
		t.Errorf("want ErrShutdownTimeout, got %v", err)
	}

	if err := <-failed; err == nil {
		t.Error("the connection of a request that did not finish in time must be cut")
	}
}
