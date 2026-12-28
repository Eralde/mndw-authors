package web

import (
	"context"
	"net/http"
	"strings"
)

type ctxKey int

const (
	stateKey ctxKey = iota
	accountKey
)

// Account is the signed-in account of a request.
type Account struct {
	ID                        int64
	Admin                     bool
	AdminVerified             bool
	AdminEnrollmentAuthorized bool
	Email                     string
	DisplayName               string
	AuthorID                  string
	CSRFToken                 string
}

// reqState is shared between the request log (outermost) and the layers inside it, so the log can name the route
// and the account that were decided further in.
type reqState struct {
	server    *Server
	route     string
	accountID int64
}

func stateOf(ctx context.Context) *reqState {
	st, _ := ctx.Value(stateKey).(*reqState)

	return st
}

// CurrentAccount returns the signed-in account of a request.
func CurrentAccount(ctx context.Context) (Account, bool) {
	a, ok := ctx.Value(accountKey).(Account)

	return a, ok
}

// ContextWithAccount returns a context that carries the account; the request log then names it by id.
func ContextWithAccount(ctx context.Context, a Account) context.Context {
	if st := stateOf(ctx); st != nil {
		st.accountID = a.ID
	}

	return context.WithValue(ctx, accountKey, a)
}

// RequireAccount lets a request through only when an account is signed in; otherwise it redirects to /login.
func RequireAccount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := CurrentAccount(r.Context()); !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// RequireAdmin lets a request through only when the signed-in account is an admin.
func RequireAdmin(next http.Handler) http.Handler {
	return RequireAccount(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a, _ := CurrentAccount(r.Context()); !a.Admin || !a.AdminVerified {
			Error(w, r, http.StatusForbidden)

			return
		}

		next.ServeHTTP(w, r)
	}))
}

func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Static files never depend on who is signed in: no lookup, and a dead cookie is not answered with Set-Cookie
		// next to a public Cache-Control.
		if s.cfg.ResolveAccount != nil && !strings.HasPrefix(r.URL.Path, "/static/") {
			a, ok, err := s.cfg.ResolveAccount(w, r)
			if err != nil {
				s.cfg.Logger.Error("look up the account", "err", err)
				Error(w, r, http.StatusInternalServerError)

				return
			}

			if ok {
				r = r.WithContext(ContextWithAccount(r.Context(), a))

				if a.Admin && !a.AdminVerified && (r.URL.Path == "/" || r.URL.Path == "/login") {
					http.Redirect(w, r, "/totp", http.StatusSeeOther)

					return
				}

				if a.Admin && !a.AdminVerified && !allowedBeforeAdminCode(r.URL.Path) {
					Error(w, r, http.StatusForbidden)

					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

func allowedBeforeAdminCode(path string) bool {
	return path == "/totp" || path == "/totp/enroll" || path == "/logout" || strings.HasPrefix(path, "/static/")
}
