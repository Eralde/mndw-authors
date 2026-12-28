package accounts

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/eralde/mndw-authors/internal/web"
)

const defaultAfterLogin = "/account"

type loginData struct {
	Next        string
	Failed      bool
	Unavailable bool
	// PasswordChanged says that the person comes from a password reset.
	PasswordChanged bool
	MessageKey      string
	WaitKey         string
}

type loginRecord struct {
	id      int64
	hash    string
	admin   bool
	blocked bool
	hasTOTP bool
}

func (s *Service) getLogin(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "login", "login.title", loginData{
		Next:            localPath(r.URL.Query().Get("next")),
		PasswordChanged: r.URL.Query().Get("reset") == "1",
	})
}

// postLogin gives one answer for an unknown address and a wrong password, and spends one password hash in each case,
// so neither the page nor the time tells them apart.
func (s *Service) postLogin(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	data := loginData{Next: localPath(r.PostForm.Get("next"))}
	password := r.PostForm.Get("password")

	// An address that is not valid has no key and counts for the client alone.
	var emailKey string

	if _, key, keyErr := normalizeEmail(r.PostForm.Get("email")); keyErr == nil {
		emailKey = key
	}

	// Counted before the lookup and the hash, for an unknown address as for a known one, and taken back below
	// when the password turns out right or no password was checked.
	counted, stopped, err := s.count(r.Context(), actionLogin, emailKey, web.ClientIP(r))
	if err != nil {
		s.log.Error("count a login", "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if stopped != nil {
		data.MessageKey, data.WaitKey = stopped.message, waitKey(stopped.wait)

		stopped.retryAfter(w)
		s.render(w, r, http.StatusTooManyRequests, "login", "login.title", data)

		return
	}

	record, found, err := s.findLogin(r.Context(), emailKey)
	if err != nil {
		s.log.Error("look up a login", "err", err)
		s.giveBack(r.Context(), counted, false)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	hash := s.dummyHash

	if found {
		hash = record.hash
	}

	matches, outdated, err := s.passwords.verify(r.Context(), hash, password)
	if errors.Is(err, errUnreadableHash) {
		// A damaged row refuses the login like a wrong password; the log is where it shows.
		s.log.Error("stored password hash cannot be read", "account", record.id)

		matches, outdated, err = false, false, nil
	}

	if err != nil {
		s.giveBack(r.Context(), counted, false)
		s.loginHashFailed(w, r, data, err)

		return
	}

	if !found || !matches || record.blocked {
		data.Failed = true

		s.render(w, r, http.StatusOK, "login", "login.title", data)

		return
	}

	s.giveBack(r.Context(), counted, true)

	// The session is made only while the account still holds the hash that was checked (or its renewal), so a
	// password that a reset or a change replaced while this request ran cannot open a session.
	current := record.hash

	if outdated {
		// The password was right, so the person is let in even when the renewal found no free slot or failed: the old
		// hash stays and the next login tries again.
		renewed, renewErr := s.renewHash(r.Context(), record, password)

		if renewErr != nil {
			s.log.Error("renew a password hash", "account", record.id, "err", renewErr)
		} else if renewed != "" {
			current = renewed
		} else {
			current = s.heldHash(r.Context(), record, password)
		}
	}

	s.signIn(w, r, record.id, data.Next, current, record.admin, record.hasTOTP)
}

// signIn gives the person a new session and sends them to next. A session id is never reused: the one the browser
// already held, if any, ends here. A login passes the hash it checked as onlyIfHash; an empty value makes the session
// unconditionally (the account was just created).
func (s *Service) signIn(w http.ResponseWriter, r *http.Request, accountID int64, next, onlyIfHash string, admin, hasTOTP bool) {
	if old, cookieErr := r.Cookie(sessionCookieName); cookieErr == nil {
		if err := s.deleteSession(r.Context(), old.Value); err != nil {
			s.log.Error("end the session replaced by a sign-in", "err", err)
		}
	}

	id, err := s.createSession(r.Context(), accountID, onlyIfHash, admin)
	if errors.Is(err, errPasswordChanged) {
		s.render(w, r, http.StatusOK, "login", "login.title", loginData{Next: next, Failed: true})

		return
	}

	if err != nil {
		s.log.Error("create a session", "account", accountID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	now := s.clock.Now()
	cookie := newSessionCookie(id, now)

	if admin {
		cookie.Expires = now.Add(adminAbsoluteLifetime)
		next = "/totp/enroll"

		if hasTOTP {
			next = "/totp"
		}
	}

	http.SetCookie(w, cookie)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Service) loginHashFailed(w http.ResponseWriter, r *http.Request, data loginData, err error) {
	if errors.Is(err, errHashBusy) {
		data.Unavailable = true

		w.Header().Set("Retry-After", "5")
		s.render(w, r, http.StatusServiceUnavailable, "login", "login.title", data)

		return
	}

	s.log.Error("check a password", "err", err)
	web.Error(w, r, http.StatusInternalServerError)
}

// findLogin looks an account up by the key of its address; no key (the address was not valid) finds none.
func (s *Service) findLogin(ctx context.Context, key string) (loginRecord, bool, error) {
	if key == "" {
		return loginRecord{}, false, nil
	}

	var record loginRecord

	err := s.db.DB().QueryRowContext(
		ctx,
		"SELECT id, password_hash, is_admin, is_blocked, totp_secret IS NOT NULL FROM accounts WHERE email_key = ?",
		key,
	).Scan(&record.id, &record.hash, &record.admin, &record.blocked, &record.hasTOTP)
	if errors.Is(err, sql.ErrNoRows) {
		return loginRecord{}, false, nil
	}

	if err != nil {
		return loginRecord{}, false, err
	}

	return record, true, nil
}

// heldHash is the hash a login can tie its session to after its own renewal changed no row. Another login of the same
// person may have renewed the hash first: when the password still matches the hash that is stored now, that hash is
// the one to use, so a right password is not refused. When the password was replaced meanwhile, the old hash is kept
// and the session is refused.
func (s *Service) heldHash(ctx context.Context, record loginRecord, password string) string {
	stored, found, err := s.findLoginByID(ctx, record.id)
	if err != nil || !found || stored == record.hash {
		if err != nil {
			s.log.Error("read a password hash again", "account", record.id, "err", err)
		}

		return record.hash
	}

	matches, _, err := s.passwords.verify(ctx, stored, password)
	if err != nil || !matches {
		return record.hash
	}

	return stored
}

// findLoginByID reads the stored hash of an account.
func (s *Service) findLoginByID(ctx context.Context, id int64) (string, bool, error) {
	var hash string

	err := s.db.DB().QueryRowContext(ctx, "SELECT password_hash FROM accounts WHERE id = ? AND is_blocked = 0", id).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}

	if err != nil {
		return "", false, err
	}

	return hash, true, nil
}

// renewHash stores the password again under the current parameters and returns the new hash, or "" when the row was
// not changed. It changes the row only while the old hash is still there, so it never brings back a password that a
// reset or a change replaced in between.
func (s *Service) renewHash(ctx context.Context, record loginRecord, password string) (string, error) {
	hash, err := s.passwords.hash(ctx, password)
	if err != nil {
		return "", err
	}

	result, err := s.db.DB().ExecContext(
		ctx,
		"UPDATE accounts SET password_hash = ? WHERE id = ? AND password_hash = ? AND is_blocked = 0",
		hash,
		record.id,
		record.hash,
	)
	if err != nil {
		return "", err
	}

	if n, rowsErr := result.RowsAffected(); rowsErr != nil || n == 0 {
		return "", rowsErr
	}

	return hash, nil
}

// localPath returns value when it is a path of this site and the default page otherwise. It refuses everything a
// browser could read as another site: an address with a scheme or host, "//host", and any backslash (some browsers
// treat it as a slash).
func localPath(value string) string {
	if value == "" || strings.Contains(value, `\`) {
		return defaultAfterLogin
	}

	parsed, err := url.Parse(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.User != nil ||
		!strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") {
		return defaultAfterLogin
	}

	return parsed.RequestURI()
}
