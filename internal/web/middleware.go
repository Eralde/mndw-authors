package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

const (
	contentSecurityPolicy = "default-src 'self'; form-action 'self'; frame-ancestors 'none'"
)

// securityHeaders is the outermost layer. Cache-Control: no-store is the default for everything (pages hold
// account data); the static files override it.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()

		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")

		next.ServeHTTP(w, r)
	})
}

// statusRecorder remembers what the layers below wrote, for the log and for the panic recovery.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}

	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}

	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)

	return n, err
}

// Flush lets a handler that asserts http.Flusher send what it has written so far.
func (r *statusRecorder) Flush() {
	if r.status == 0 {
		r.status = http.StatusOK
	}

	_ = http.NewResponseController(r.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the real writer (flush, deadlines).
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// requestLog writes one line per request after it ended: method, route, status, size, duration and the account id.
// It never writes the query string, the body, a header or the path: a route is named by its pattern, so a token in
// a path (the pattern says "{token}") does not reach the log. A request that no route handled (an early 413, a
// refused host, the mux's redirect of an unclean path) has route "-".
func (s *Server) requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		st := &reqState{server: s}
		rec := &statusRecorder{ResponseWriter: w}

		r = r.WithContext(context.WithValue(r.Context(), stateKey, st))

		defer func() {
			attrs := []any{
				"method", r.Method,
				"status", rec.status,
				"bytes", rec.bytes,
				"duration_ms", time.Since(start).Milliseconds(),
			}

			route := st.route

			if route == "" {
				route = "-"
			}

			attrs = append(attrs, "route", route)

			if st.accountID != 0 {
				attrs = append(attrs, "account", st.accountID)
			}

			level := slog.LevelInfo

			if rec.status >= 500 {
				level = slog.LevelError
			}

			s.cfg.Logger.Log(r.Context(), level, "request", attrs...)
		}()

		next.ServeHTTP(rec, r)
	})
}

// recoverer turns a panic into the 500 page and a log line with the stack. The log names the type of the panic
// value, and the message only for a runtime error (an index out of range holds no user data); any other value
// could hold an address or a token. http.ErrAbortHandler is the standard way to cut a response and passes through.
func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()

			if v == nil {
				return
			}

			detail := fmt.Sprintf("%T", v)

			if err, ok := v.(error); ok {
				if errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}

				var rerr runtime.Error

				if errors.As(err, &rerr) {
					detail = rerr.Error()
				}
			}

			s.cfg.Logger.Error("panic in a handler", "panic", detail, "stack", string(debug.Stack()))

			// A response that has started cannot become a 500 page. Returning would end it as if it were complete,
			// so the connection is cut instead and the client sees an error.
			if rec, ok := w.(*statusRecorder); ok && rec.status != 0 {
				panic(http.ErrAbortHandler)
			}

			Error(w, r, http.StatusInternalServerError)
		}()

		next.ServeHTTP(w, r)
	})
}

// bodyLimit refuses a request that announces a body over the cap and caps the bytes of every other body, so a
// body without a length that grows past the cap fails the read with a *http.MaxBytesError (ParseForm answers 413).
func (s *Server) bodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > s.cfg.MaxBodyBytes {
			Error(w, r, http.StatusRequestEntityTooLarge)

			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)

		next.ServeHTTP(w, r)
	})
}

func isTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError

	return errors.As(err, &tooLarge)
}

// localOnly refuses a request whose Host is not the local machine, with the error page and the security
// headers (the layer sits below them).
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLocalHost(r.Host) {
			Error(w, r, http.StatusMisdirectedRequest)

			return
		}

		next.ServeHTTP(w, r)
	})
}

func isLocalHost(hostport string) bool {
	host := hostport

	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}

	host = strings.Trim(strings.ToLower(host), "[]")

	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
