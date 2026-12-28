package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/eralde/mndw-authors/internal/web"
)

var errSessionEnded = errors.New("the session ended while the request ran")

// accountData is the account page. Changed says the person comes from a password change.
type accountData struct {
	MessageKey string
	WaitKey    string
	Changed    bool
}

func (s *Service) getAccount(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "account", "account.title", accountData{Changed: r.URL.Query().Get("changed") == "1"})
}

func (s *Service) accountFailed(w http.ResponseWriter, r *http.Request, status int, key, waitKey string) {
	s.render(w, r, status, "account", "account.title", accountData{MessageKey: key, WaitKey: waitKey})
}

// postChangePassword changes the password of the signed-in account. The current password is checked first and a wrong
// one counts like a failed login. Then every other session ends, this one goes on under a new id and a new CSRF
// token, and every reset link of the account ends. The change is written only while the account still holds the hash
// that was checked, so a reset that happened in between is never overwritten.
func (s *Service) postChangePassword(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	account, _ := web.CurrentAccount(r.Context())
	current := r.PostForm.Get("current_password")
	next := r.PostForm.Get("new_password")

	if !validPassword(next) {
		s.accountFailed(w, r, http.StatusBadRequest, "account.password_invalid", "")

		return
	}

	_, emailKey, err := normalizeEmail(account.Email)
	if err != nil {
		s.log.Error("read the address of a signed-in account", "account", account.ID)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	counted, stopped, err := s.count(r.Context(), actionChange, emailKey, web.ClientIP(r))
	if err != nil {
		s.log.Error("count a password change", "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if stopped != nil {
		stopped.retryAfter(w)
		s.accountFailed(w, r, http.StatusTooManyRequests, stopped.message, waitKey(stopped.wait))

		return
	}

	var oldHash string

	err = s.db.DB().QueryRowContext(r.Context(), "SELECT password_hash FROM accounts WHERE id = ? AND is_blocked = 0", account.ID).Scan(&oldHash)
	if err != nil {
		s.log.Error("read the password hash", "account", account.ID, "err", err)
		s.giveBack(r.Context(), counted, false)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	matches, _, err := s.passwords.verify(r.Context(), oldHash, current)
	if errors.Is(err, errUnreadableHash) {
		s.log.Error("stored password hash cannot be read", "account", account.ID)

		matches, err = false, nil
	}

	if err != nil {
		s.giveBack(r.Context(), counted, false)
		s.changeHashFailed(w, r, err)

		return
	}

	if !matches {
		s.accountFailed(w, r, http.StatusForbidden, "account.password_wrong", "")

		return
	}

	s.giveBack(r.Context(), counted, true)

	newHash, err := s.passwords.hash(r.Context(), next)
	if err != nil {
		s.changeHashFailed(w, r, err)

		return
	}

	cookie, cookieErr := r.Cookie(sessionCookieName)

	if cookieErr != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)

		return
	}

	id, expires, err := s.storePasswordChange(r.Context(), account.ID, cookie.Value, oldHash, newHash, account.Admin)
	if errors.Is(err, errPasswordChanged) {
		s.accountFailed(w, r, http.StatusConflict, "account.changed_meanwhile", "")

		return
	}

	if errors.Is(err, errSessionEnded) {
		http.Redirect(w, r, "/login", http.StatusSeeOther)

		return
	}

	if err != nil {
		s.log.Error("change a password", "account", account.ID, "err", err)
		s.accountFailed(w, r, http.StatusInternalServerError, "account.change_unavailable", "")

		return
	}

	renewed := newSessionCookie(id, s.clock.Now())
	renewed.Expires = expires

	http.SetCookie(w, renewed)
	s.sendChangedNotice(r, account.ID, account.Email)

	if account.Admin {
		http.Redirect(w, r, "/totp?changed=1", http.StatusSeeOther)

		return
	}

	http.Redirect(w, r, "/account?changed=1", http.StatusSeeOther)
}

func (s *Service) changeHashFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errHashBusy) {
		w.Header().Set("Retry-After", "5")
		s.accountFailed(w, r, http.StatusServiceUnavailable, "create.busy", "")

		return
	}

	s.log.Error("check or hash a password", "err", err)
	web.Error(w, r, http.StatusInternalServerError)
}

// storePasswordChange writes the new hash, ends the other sessions, gives this one a new id and CSRF token, and
// deletes the reset links, all or nothing. An admin starts a new half-open and absolute lifetime because the person
// has just given both password and authenticator. It returns the new session id and the time the cookie ends.
func (s *Service) storePasswordChange(ctx context.Context, accountID int64, sessionID, oldHash, newHash string, admin bool) (string, time.Time, error) {
	id, err := randomToken()
	if err != nil {
		return "", time.Time{}, err
	}

	csrf, err := randomToken()
	if err != nil {
		return "", time.Time{}, err
	}

	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("begin a password change: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(
		ctx,
		"UPDATE accounts SET password_hash = ? WHERE id = ? AND password_hash = ? AND is_blocked = 0",
		newHash,
		accountID,
		oldHash,
	)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("store the password: %w", err)
	}

	if n, rowsErr := result.RowsAffected(); rowsErr != nil || n == 0 {
		return "", time.Time{}, errors.Join(errPasswordChanged, rowsErr)
	}

	old := hashToken(sessionID)

	if _, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE account_id = ? AND token_hash <> ?", accountID, old); err != nil {
		return "", time.Time{}, fmt.Errorf("end the other sessions: %w", err)
	}

	var createdAt int64
	now := toStored(s.clock.Now())

	err = tx.QueryRowContext(
		ctx,
		`UPDATE sessions SET token_hash = ?, csrf_token = ?, last_seen_at = ?,
		created_at = CASE WHEN ? THEN ? ELSE created_at END, admin_totp_verified = 0,
		admin_enrollment_authorized = 0 WHERE token_hash = ? AND account_id = ? RETURNING created_at`,
		hashToken(id),
		csrf,
		now,
		admin,
		now,
		old,
		accountID,
	).Scan(&createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		// The session ended while the request ran (a logout in another tab): nothing changes and the person signs in.
		return "", time.Time{}, errSessionEnded
	}

	if err != nil {
		return "", time.Time{}, fmt.Errorf("renew the session: %w", err)
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM reset_links WHERE account_id = ?", accountID); err != nil {
		return "", time.Time{}, fmt.Errorf("remove the reset links: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return "", time.Time{}, fmt.Errorf("finish a password change: %w", err)
	}

	_, absolute := lifetimes(admin)

	return id, fromStored(createdAt).Add(absolute), nil
}
