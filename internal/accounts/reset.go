package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/web"
)

// resetData is the page that asks for a reset.
type resetData struct {
	Email      string
	MessageKey string
	WaitKey    string
	// Unavailable says that no letter can be sent at all (no mail provider is set up).
	Unavailable bool
	Done        bool
}

// newPasswordData is the page behind a reset link. Valid is false for a link that is expired, used, unknown or of
// an account that no longer has an address: one page for all of them.
type newPasswordData struct {
	Token      string
	Email      string
	MessageKey string
	WaitKey    string
	Valid      bool
}

func (s *Service) getReset(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "reset", "reset.title", resetData{Unavailable: s.sender == nil})
}

// postReset answers every valid address with the same page. Whether a letter goes out is decided in the database
// step and carried out after the answer: a known address gets a letter with a link, an unknown one gets none, and the
// request does the same work for both (count, one lookup, one insert), so neither the page nor the time of the answer
// tells them apart. Nothing is stored about an unknown address. A letter that cannot be sent is seen only in the log;
// the person can ask again.
func (s *Service) postReset(w http.ResponseWriter, r *http.Request) {
	if s.sender == nil {
		s.render(w, r, http.StatusServiceUnavailable, "reset", "reset.title", resetData{Unavailable: true})

		return
	}

	if !web.ParseForm(w, r) {
		return
	}

	form := resetData{Email: strings.TrimSpace(r.PostForm.Get("email"))}

	_, key, err := normalizeEmail(form.Email)
	if err != nil {
		form.MessageKey = "signup.invalid_email"

		s.render(w, r, http.StatusBadRequest, "reset", "reset.title", form)

		return
	}

	_, stopped, err := s.count(r.Context(), actionReset, key, web.ClientIP(r))
	if err != nil {
		s.log.Error("count a reset request", "err", err)
		s.resetUnavailable(w, r)

		return
	}

	if stopped != nil {
		form.MessageKey, form.WaitKey = stopped.message, waitKey(stopped.wait)

		stopped.retryAfter(w)
		s.render(w, r, http.StatusTooManyRequests, "reset", "reset.title", form)

		return
	}

	token, err := randomToken()
	if err != nil {
		s.log.Error("make a reset token", "err", err)
		s.resetUnavailable(w, r)

		return
	}

	accountID, address, err := s.storeReset(r.Context(), key, hashToken(token))
	if err != nil {
		s.log.Error("store a reset link", "err", err)
		s.resetUnavailable(w, r)

		return
	}

	if address != "" {
		tr := s.catalog.Translator(i18n.Match(r.Header.Get("Accept-Language")))
		msg := mail.Message{
			To:      address,
			Subject: tr.T("letter.reset.subject"),
			Text:    tr.T("letter.reset.first", s.baseURL+"/reset/"+token) + "\n\n" + tr.T("letter.signature") + "\n",
		}

		// A letter that fails leaves its link; the link ends after an hour like the others. It is not deleted: a send
		// that timed out or was cut at shutdown may still have reached the mailbox.
		s.sendLater("reset", actionResetLetter, accountID, msg)
	}

	s.render(w, r, http.StatusAccepted, "reset", "reset.title", resetData{Done: true})
}

func (s *Service) resetUnavailable(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusServiceUnavailable, "reset", "reset.title", resetData{MessageKey: "reset.unavailable"})
}

// storeReset writes the link of a request in one transaction, after removing expired ones. An address that no account
// uses gets the same row with no account (it can never be used). Earlier links of the account stay valid. It returns
// the account and the address stored for it, where the letter goes (not the spelling that was typed); both are empty
// for an unknown address.
func (s *Service) storeReset(ctx context.Context, emailKey string, tokenHash []byte) (int64, string, error) {
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, "", fmt.Errorf("begin a reset request: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	now := s.clock.Now()

	if _, err = tx.ExecContext(ctx, "DELETE FROM reset_links WHERE expires_at <= ?", toStored(now)); err != nil {
		return 0, "", fmt.Errorf("remove expired reset links: %w", err)
	}

	var (
		found   sql.NullInt64
		address sql.NullString
	)

	err = tx.QueryRowContext(ctx, "SELECT id, email FROM accounts WHERE email_key = ? AND is_blocked = 0", emailKey).Scan(&found, &address)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", fmt.Errorf("look up the address: %w", err)
	}

	_, err = tx.ExecContext(
		ctx,
		"INSERT INTO reset_links (token_hash, account_id, expires_at) VALUES (?, ?, ?)",
		tokenHash,
		found,
		toStored(now.Add(resetLifetime)),
	)
	if err != nil {
		return 0, "", fmt.Errorf("store the reset link: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return 0, "", fmt.Errorf("finish a reset request: %w", err)
	}

	return found.Int64, address.String, nil
}

// resetQuery finds a link that can still be used: it is known, it has not expired, and its account still has an
// address (a deleted account has none and no reset).
const resetQuery = `SELECT accounts.id, accounts.email FROM reset_links
	JOIN accounts ON accounts.id = reset_links.account_id
	WHERE reset_links.token_hash = ? AND reset_links.expires_at > ? AND accounts.email_key IS NOT NULL AND accounts.is_blocked = 0`

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Service) resetAccount(ctx context.Context, q queryer, token string) (int64, string, bool, error) {
	var (
		id    int64
		email string
	)

	err := q.QueryRowContext(ctx, resetQuery, hashToken(token), toStored(s.clock.Now())).Scan(&id, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}

	if err != nil {
		return 0, "", false, fmt.Errorf("look up the reset link: %w", err)
	}

	return id, email, true, nil
}

// getResetLink shows the page behind the link and changes nothing: mail scanners and link previews open every link in
// a letter. It names the address the password is for.
func (s *Service) getResetLink(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")

	_, email, live, err := s.resetAccount(r.Context(), s.db.DB(), token)
	if err != nil {
		s.log.Error("look up a reset link", "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	s.render(w, r, http.StatusOK, "newpassword", "newpassword.title", newPasswordData{Token: token, Email: email, Valid: live})
}

// postResetLink sets the new password. The link is checked before the password is hashed and again inside the
// transaction that writes the hash, deletes every reset link of the account and ends every session. It does not sign
// the person in: a reset proves a mailbox and nothing else, and an admin's sign-in will need a second proof, so a reset
// never opens a session of any account; an administrator must enter a current authenticator code after signing in.
// It also works while sign-up is closed.
func (s *Service) postResetLink(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	token := r.PathValue("token")

	accountID, email, live, err := s.resetAccount(r.Context(), s.db.DB(), token)
	if err != nil {
		s.log.Error("look up a reset link", "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if !live {
		s.render(w, r, http.StatusOK, "newpassword", "newpassword.title", newPasswordData{})

		return
	}

	form := newPasswordData{Token: token, Email: email, Valid: true}
	password := r.PostForm.Get("password")

	if !validPassword(password) {
		s.newPasswordFailed(w, r, http.StatusBadRequest, form, "create.invalid_password")

		return
	}

	counted, stopped, err := s.count(r.Context(), actionSetPassword, "", web.ClientIP(r))
	if err != nil {
		s.log.Error("count a new password", "err", err)
		s.newPasswordFailed(w, r, http.StatusInternalServerError, form, "newpassword.unavailable")

		return
	}

	if stopped != nil {
		form.WaitKey = waitKey(stopped.wait)

		stopped.retryAfter(w)
		s.newPasswordFailed(w, r, http.StatusTooManyRequests, form, stopped.message)

		return
	}

	hash, err := s.passwords.hash(r.Context(), password)
	if errors.Is(err, errHashBusy) {
		s.giveBack(r.Context(), counted, false)
		w.Header().Set("Retry-After", "5")
		s.newPasswordFailed(w, r, http.StatusServiceUnavailable, form, "create.busy")

		return
	}

	if err != nil {
		s.log.Error("hash a password", "err", err)
		s.giveBack(r.Context(), counted, false)
		s.newPasswordFailed(w, r, http.StatusInternalServerError, form, "newpassword.unavailable")

		return
	}

	err = s.setPasswordFromLink(r.Context(), token, accountID, hash)

	switch {
	case errors.Is(err, errLinkDead):
		s.render(w, r, http.StatusOK, "newpassword", "newpassword.title", newPasswordData{})

		return
	case err != nil:
		s.log.Error("set a password from a reset link", "account", accountID, "err", err)
		s.newPasswordFailed(w, r, http.StatusInternalServerError, form, "newpassword.unavailable")

		return
	}

	s.sendChangedNotice(r, accountID, email)
	http.Redirect(w, r, "/login?reset=1", http.StatusSeeOther)
}

func (s *Service) newPasswordFailed(w http.ResponseWriter, r *http.Request, status int, form newPasswordData, key string) {
	form.MessageKey = key

	s.render(w, r, status, "newpassword", "newpassword.title", form)
}

func (s *Service) setPasswordFromLink(ctx context.Context, token string, accountID int64, hash string) error {
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin a password reset: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	id, _, live, err := s.resetAccount(ctx, tx, token)
	if err != nil {
		return err
	}

	if !live || id != accountID {
		return errLinkDead
	}

	var emailKey string

	err = tx.QueryRowContext(
		ctx,
		"UPDATE accounts SET password_hash = ? WHERE id = ? AND email_key IS NOT NULL AND is_blocked = 0 RETURNING email_key",
		hash,
		id,
	).Scan(&emailKey)
	if errors.Is(err, sql.ErrNoRows) {
		return errLinkDead
	}

	if err != nil {
		return fmt.Errorf("store the password: %w", err)
	}

	for _, statement := range []struct{ name, query string }{
		{"remove the reset links", "DELETE FROM reset_links WHERE account_id = ?"},
		{"end the sessions", "DELETE FROM sessions WHERE account_id = ?"},
	} {
		if _, err = tx.ExecContext(ctx, statement.query, id); err != nil {
			return fmt.Errorf("%s: %w", statement.name, err)
		}
	}

	// A locked-out owner gets in: the failures counted for this address (by pair and in all) are cleared. The failures
	// of a client stay with the client. A pair key is "client|address"; a client has no "|".
	_, err = tx.ExecContext(
		ctx,
		`DELETE FROM request_limits
		WHERE (rule = 'login-address' AND key = ?1) OR (rule = 'login-pair' AND substr(key, instr(key, '|') + 1) = ?1)`,
		emailKey,
	)
	if err != nil {
		return fmt.Errorf("clear the login counters: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("finish a password reset: %w", err)
	}

	return nil
}

// sendChangedNotice tells the address that the password changed. It holds no link that does anything by itself: the
// address it names only shows the page that asks for a reset. When the letter cannot be sent the change stays; the log
// says so with the account id.
func (s *Service) sendChangedNotice(r *http.Request, accountID int64, email string) {
	if s.sender == nil {
		return
	}

	tr := s.catalog.Translator(i18n.Match(r.Header.Get("Accept-Language")))

	s.sendLater("password changed", 0, accountID, mail.Message{
		To:      email,
		Subject: tr.T("letter.changed.subject"),
		Text:    tr.T("letter.changed.first", s.baseURL+"/reset") + "\n\n" + tr.T("letter.signature") + "\n",
	})
}
