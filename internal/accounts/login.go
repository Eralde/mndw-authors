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
	MessageKey  string
	WaitKey     string
}

type loginRecord struct {
	id   int64
	hash string
}

func (s *Service) getLogin(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "login", "login.title", loginData{Next: localPath(r.URL.Query().Get("next"))})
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

	if !found || !matches {
		data.Failed = true

		s.render(w, r, http.StatusOK, "login", "login.title", data)

		return
	}

	s.giveBack(r.Context(), counted, true)

	if outdated {
		// The password was right, so the person is let in even when the renewal found no free slot or failed: the old
		// hash stays and the next login tries again.
		if err = s.renewHash(r.Context(), record, password); err != nil {
			s.log.Error("renew a password hash", "account", record.id, "err", err)
		}
	}

	s.signIn(w, r, record.id, data.Next)
}

// signIn gives the person a new session and sends them to next. A session id is never reused: the one the browser
// already held, if any, ends here.
func (s *Service) signIn(w http.ResponseWriter, r *http.Request, accountID int64, next string) {
	if old, cookieErr := r.Cookie(sessionCookieName); cookieErr == nil {
		if err := s.deleteSession(r.Context(), old.Value); err != nil {
			s.log.Error("end the session replaced by a sign-in", "err", err)
		}
	}

	id, err := s.createSession(r.Context(), accountID)
	if err != nil {
		s.log.Error("create a session", "account", accountID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	http.SetCookie(w, newSessionCookie(id, s.clock.Now()))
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
		"SELECT id, password_hash FROM accounts WHERE email_key = ?",
		key,
	).Scan(&record.id, &record.hash)
	if errors.Is(err, sql.ErrNoRows) {
		return loginRecord{}, false, nil
	}

	if err != nil {
		return loginRecord{}, false, err
	}

	return record, true, nil
}

// renewHash stores the password again under the current parameters. It changes the row only while the old hash is
// still there, so it never undoes a password change that happened in between.
func (s *Service) renewHash(ctx context.Context, record loginRecord, password string) error {
	hash, err := s.passwords.hash(ctx, password)
	if err != nil {
		return err
	}

	_, err = s.db.DB().ExecContext(
		ctx,
		"UPDATE accounts SET password_hash = ? WHERE id = ? AND password_hash = ?",
		hash,
		record.id,
		record.hash,
	)

	return err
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
