package accounts

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/eralde/mndw-authors/internal/web"
)

const (
	sessionCookieName = "__Host-session"

	// A session is refreshed at most this often, so a signed-in browser does not write the database on every page.
	sessionTouchAfter = time.Hour

	authorIdleLifetime     = 7 * 24 * time.Hour
	authorAbsoluteLifetime = 30 * 24 * time.Hour
	adminIdleLifetime      = 2 * time.Hour
	adminAbsoluteLifetime  = 12 * time.Hour
	adminHalfOpenLifetime  = 10 * time.Minute
)

// lifetimes are the idle and absolute limits of a session of this kind of account.
func lifetimes(admin bool) (time.Duration, time.Duration) {
	if admin {
		return adminIdleLifetime, adminAbsoluteLifetime
	}

	return authorIdleLifetime, authorAbsoluteLifetime
}

// errPasswordChanged means the password of the account is not the one that was checked: a reset or a change replaced
// it while the request ran.
var errPasswordChanged = errors.New("the password changed meanwhile")

// createSession stores a session under a new random id and returns the id for the cookie. Expired sessions are
// deleted here, at login, so no timer is needed. With onlyIfHash the session is stored only while the account still
// holds that password hash, in the same statement.
func (s *Service) createSession(ctx context.Context, accountID int64, onlyIfHash string, expectedAdmin bool) (string, error) {
	id, err := randomToken()
	if err != nil {
		return "", err
	}

	csrf, err := randomToken()
	if err != nil {
		return "", err
	}

	now := toStored(s.clock.Now())

	if err = s.deleteExpiredSessions(ctx, now); err != nil {
		return "", err
	}

	if err = s.deleteExpiredLinks(ctx); err != nil {
		return "", err
	}

	result, err := s.db.DB().ExecContext(
		ctx,
		`INSERT INTO sessions (token_hash, account_id, csrf_token, created_at, last_seen_at)
		SELECT ?, ?, ?, ?, ? WHERE EXISTS (
			SELECT 1 FROM accounts WHERE id = ? AND is_blocked = 0 AND is_admin = ? AND (? = '' OR password_hash = ?)
		)`,
		hashToken(id),
		accountID,
		csrf,
		now,
		now,
		accountID,
		expectedAdmin,
		onlyIfHash,
		onlyIfHash,
	)
	if err != nil {
		return "", fmt.Errorf("store a session: %w", err)
	}

	if n, rowsErr := result.RowsAffected(); rowsErr != nil || n == 0 {
		return "", errors.Join(errPasswordChanged, rowsErr)
	}

	return id, nil
}

func (s *Service) deleteExpiredSessions(ctx context.Context, now int64) error {
	_, err := s.db.DB().ExecContext(
		ctx,
		`DELETE FROM sessions WHERE CASE (SELECT is_admin FROM accounts WHERE accounts.id = sessions.account_id)
			WHEN 1 THEN last_seen_at <= ? OR created_at <= ?
			ELSE last_seen_at <= ? OR created_at <= ?
		END`,
		now-adminIdleLifetime.Microseconds(),
		now-adminAbsoluteLifetime.Microseconds(),
		now-authorIdleLifetime.Microseconds(),
		now-authorAbsoluteLifetime.Microseconds(),
	)
	if err != nil {
		return fmt.Errorf("delete expired sessions: %w", err)
	}

	return nil
}

func (s *Service) deleteSession(ctx context.Context, sessionID string) error {
	_, err := s.db.DB().ExecContext(ctx, "DELETE FROM sessions WHERE token_hash = ?", hashToken(sessionID))

	return err
}

// ResolveAccount is the web server's lookup. A cookie that holds no live session is cleared. The row is written
// only when the idle time is at least sessionTouchAfter old; an error means the lookup failed, never "signed out".
func (s *Service) ResolveAccount(w http.ResponseWriter, r *http.Request) (web.Account, bool, error) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return web.Account{}, false, nil
	}

	if raw, decodeErr := base64.RawURLEncoding.DecodeString(cookie.Value); decodeErr != nil || len(raw) != 32 {
		clearSessionCookie(w)

		return web.Account{}, false, nil
	}

	var (
		account                               web.Account
		createdAt, lastSeen                   int64
		admin, verified, enrollmentAuthorized int
	)

	id := hashToken(cookie.Value)

	err = s.db.DB().QueryRowContext(
		r.Context(),
		`SELECT accounts.id, accounts.email, accounts.display_name, accounts.author_id, accounts.is_admin,
			sessions.csrf_token, sessions.created_at, sessions.last_seen_at,
			sessions.admin_totp_verified, sessions.admin_enrollment_authorized
		FROM sessions JOIN accounts ON accounts.id = sessions.account_id
		WHERE sessions.token_hash = ? AND accounts.email_key IS NOT NULL AND accounts.is_blocked = 0`,
		id,
	).Scan(
		&account.ID,
		&account.Email,
		&account.DisplayName,
		&account.AuthorID,
		&admin,
		&account.CSRFToken,
		&createdAt,
		&lastSeen,
		&verified,
		&enrollmentAuthorized,
	)
	if errors.Is(err, sql.ErrNoRows) {
		clearSessionCookie(w)

		return web.Account{}, false, nil
	}

	if err != nil {
		return web.Account{}, false, fmt.Errorf("look up a session: %w", err)
	}

	account.Admin = admin == 1
	account.AdminVerified = account.Admin && verified == 1
	account.AdminEnrollmentAuthorized = account.Admin && enrollmentAuthorized == 1
	now := s.clock.Now()
	idle, absolute := lifetimes(account.Admin)

	if account.Admin && !account.AdminVerified && now.Sub(fromStored(createdAt)) >= adminHalfOpenLifetime {
		if err := s.deleteSession(r.Context(), cookie.Value); err != nil {
			return web.Account{}, false, fmt.Errorf("delete an expired half-open session: %w", err)
		}

		clearSessionCookie(w)

		return web.Account{}, false, nil
	}

	if now.Sub(fromStored(lastSeen)) >= idle || now.Sub(fromStored(createdAt)) >= absolute {
		if err := s.deleteSession(r.Context(), cookie.Value); err != nil {
			return web.Account{}, false, fmt.Errorf("delete an expired session: %w", err)
		}

		clearSessionCookie(w)

		return web.Account{}, false, nil
	}

	if now.Sub(fromStored(lastSeen)) >= sessionTouchAfter {
		_, err := s.db.DB().ExecContext(
			r.Context(),
			"UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?",
			toStored(now),
			id,
		)
		if err != nil {
			return web.Account{}, false, fmt.Errorf("refresh a session: %w", err)
		}
	}

	return account, true, nil
}

// newSessionCookie is the cookie of a new session. The attributes are the same in development: a browser that
// refuses a Secure cookie on plain http cannot sign in there.
func newSessionCookie(id string, now time.Time) *http.Cookie {
	return &http.Cookie{
		Name:     sessionCookieName,
		Value:    id,
		Path:     "/",
		Expires:  now.Add(authorAbsoluteLifetime),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

func clearSessionCookie(w http.ResponseWriter) {
	cookie := newSessionCookie("", time.Unix(0, 0))
	cookie.Expires = time.Unix(0, 0)
	cookie.MaxAge = -1

	http.SetCookie(w, cookie)
}

// postLogout deletes the session row on the server, so a copied cookie stops working too.
func (s *Service) postLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		if err := s.deleteSession(r.Context(), cookie.Value); err != nil {
			s.log.Error("delete a session at logout", "err", err)
			web.Error(w, r, http.StatusInternalServerError)

			return
		}
	}

	clearSessionCookie(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
