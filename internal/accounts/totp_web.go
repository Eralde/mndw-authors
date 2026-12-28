package accounts

import (
	"context"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/eralde/mndw-authors/internal/web"
)

type totpData struct {
	Authorized           bool
	Secret               string
	URI                  string
	Failed               bool
	EnrollmentCodeFailed bool
	MessageKey           string
	WaitKey              string
}

var errTOTPRejected = errors.New("authenticator code is invalid or already used")

func (s *Service) getTOTPEnroll(w http.ResponseWriter, r *http.Request) {
	account, ok := web.CurrentAccount(r.Context())

	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)

		return
	}

	if !account.Admin {
		web.Error(w, r, http.StatusForbidden)

		return
	}

	if account.AdminVerified {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)

		return
	}

	if err := s.management.requireKey(); err != nil {
		s.log.Error("authenticator setup is unavailable", "account", account.ID)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if !account.AdminEnrollmentAuthorized {
		s.render(w, r, http.StatusOK, "totp-enroll", "totp.enroll_title", totpData{})

		return
	}

	encoded, err := s.management.pendingSecret(r.Context(), account.ID)
	if err != nil {
		s.log.Error("read pending authenticator setup", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	s.render(w, r, http.StatusOK, "totp-enroll", "totp.enroll_title", s.enrollmentData(account, encoded))
}

func (s *Service) postTOTPEnroll(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	account, ok := web.CurrentAccount(r.Context())

	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)

		return
	}

	if !account.Admin {
		web.Error(w, r, http.StatusForbidden)

		return
	}

	if account.AdminVerified {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)

		return
	}

	if err := s.management.requireKey(); err != nil {
		s.log.Error("authenticator setup is unavailable", "account", account.ID)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if account.AdminEnrollmentAuthorized {
		s.acceptEnrollmentCode(w, r, account)

		return
	}

	counted, stopped, err := s.countAdminCodes(r.Context(), account, web.ClientIP(r))
	if err != nil {
		s.log.Error("count an authenticator code", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if stopped != nil {
		stopped.retryAfter(w)
		s.render(w, r, http.StatusTooManyRequests, "totp-enroll", "totp.enroll_title", totpData{
			MessageKey: stopped.message,
			WaitKey:    waitKey(stopped.wait),
		})

		return
	}

	sessionID, err := sessionIDFromRequest(r)
	if err != nil {
		s.log.Error("read the enrollment session", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	secret, accepted, err := s.management.beginEnrollment(
		r.Context(),
		account.ID,
		sessionID,
		r.PostForm.Get("enrollment_code"),
	)
	if err != nil {
		s.log.Error("begin authenticator enrollment", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if !accepted {
		s.render(w, r, http.StatusOK, "totp-enroll", "totp.enroll_title", totpData{EnrollmentCodeFailed: true})

		return
	}

	s.giveBack(r.Context(), counted, false)
	s.render(w, r, http.StatusOK, "totp-enroll", "totp.enroll_title", s.enrollmentData(account, secret))
}

func (s *Service) acceptEnrollmentCode(w http.ResponseWriter, r *http.Request, account web.Account) {
	counted, stopped, err := s.countAdminCodes(r.Context(), account, web.ClientIP(r))
	if err != nil {
		s.log.Error("count an authenticator code", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if stopped != nil {
		stopped.retryAfter(w)

		secret, loadErr := s.management.pendingSecret(r.Context(), account.ID)

		if loadErr != nil {
			s.log.Error("read pending authenticator setup", "account", account.ID, "err", loadErr)
			web.Error(w, r, http.StatusInternalServerError)

			return
		}

		data := s.enrollmentData(account, secret)
		data.MessageKey = stopped.message
		data.WaitKey = waitKey(stopped.wait)

		s.render(w, r, http.StatusTooManyRequests, "totp-enroll", "totp.enroll_title", data)

		return
	}

	encoded, err := s.management.pendingSecret(r.Context(), account.ID)
	if err != nil {
		s.log.Error("read pending authenticator setup", "account", account.ID, "err", err)
		s.giveBack(r.Context(), counted, false)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded)
	if err != nil {
		s.log.Error("decode pending authenticator setup", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	step, matched := matchingTOTP(secret, r.PostForm.Get("code"), s.clock.Now())

	if !matched {
		data := s.enrollmentData(account, encoded)
		data.Failed = true

		s.render(w, r, http.StatusOK, "totp-enroll", "totp.enroll_title", data)

		return
	}

	s.acceptAdminCode(w, r, account, step, true, counted)
}

func (s *Service) getTOTP(w http.ResponseWriter, r *http.Request) {
	account, ok := web.CurrentAccount(r.Context())

	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)

		return
	}

	if !account.Admin {
		web.Error(w, r, http.StatusForbidden)

		return
	}

	if account.AdminVerified {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)

		return
	}

	active, err := s.management.hasActiveTOTP(r.Context(), account.ID)
	if err != nil {
		s.log.Error("check authenticator state", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if !active {
		http.Redirect(w, r, "/totp/enroll", http.StatusSeeOther)

		return
	}

	data := totpData{}

	if r.URL.Query().Get("changed") == "1" {
		data.MessageKey = "account.password_changed"
	}

	s.render(w, r, http.StatusOK, "totp", "totp.title", data)
}

func (s *Service) postTOTP(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	account, ok := web.CurrentAccount(r.Context())

	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)

		return
	}

	if !account.Admin {
		web.Error(w, r, http.StatusForbidden)

		return
	}

	if account.AdminVerified {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)

		return
	}

	secret, err := s.management.activeSecret(r.Context(), account.ID)
	if err != nil {
		s.log.Error("read authenticator secret", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if len(secret) == 0 {
		http.Redirect(w, r, "/totp/enroll", http.StatusSeeOther)

		return
	}

	counted, stopped, err := s.countAdminCodes(r.Context(), account, web.ClientIP(r))
	if err != nil {
		s.log.Error("count an authenticator code", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if stopped != nil {
		stopped.retryAfter(w)
		s.render(w, r, http.StatusTooManyRequests, "totp", "totp.title", totpData{
			MessageKey: stopped.message,
			WaitKey:    waitKey(stopped.wait),
		})

		return
	}

	step, matched := matchingTOTP(secret, r.PostForm.Get("code"), s.clock.Now())

	if !matched {
		s.render(w, r, http.StatusOK, "totp", "totp.title", totpData{Failed: true})

		return
	}

	s.acceptAdminCode(w, r, account, step, false, counted)
}

func (s *Service) acceptAdminCode(
	w http.ResponseWriter,
	r *http.Request,
	account web.Account,
	step int64,
	enrolling bool,
	counted []held,
) {
	sessionID, err := sessionIDFromRequest(r)
	if err != nil {
		s.log.Error("read the authenticator session", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	id, expires, err := s.management.acceptTOTP(r.Context(), account.ID, sessionID, step, enrolling)
	if errors.Is(err, errTOTPRejected) || errors.Is(err, errSessionEnded) {
		if enrolling {
			secret, secretErr := s.management.pendingSecret(r.Context(), account.ID)

			if secretErr != nil {
				s.log.Error("read pending authenticator setup", "account", account.ID, "err", secretErr)
				web.Error(w, r, http.StatusInternalServerError)

				return
			}

			data := s.enrollmentData(account, secret)
			data.Failed = true

			s.render(w, r, http.StatusOK, "totp-enroll", "totp.enroll_title", data)

			return
		}

		s.render(w, r, http.StatusOK, "totp", "totp.title", totpData{Failed: true})

		return
	}

	if err != nil {
		s.log.Error("accept authenticator code", "account", account.ID, "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	s.giveBack(r.Context(), counted, false)

	cookie := newSessionCookie(id, s.clock.Now())
	cookie.Expires = expires

	http.SetCookie(w, cookie)
	s.management.logAcceptedAdminSignIn(account.ID)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Service) getAdminHome(w http.ResponseWriter, r *http.Request) {
	account, ok := web.CurrentAccount(r.Context())

	if !ok || !account.Admin || !account.AdminVerified {
		web.Error(w, r, http.StatusForbidden)

		return
	}

	s.render(w, r, http.StatusOK, "admin", "admin.title", struct{ Name string }{Name: account.DisplayName})
}

func (s *Service) enrollmentData(account web.Account, secret string) totpData {
	return totpData{
		Authorized: true,
		Secret:     groupedSecret(secret),
		URI:        authenticatorURI(account.AuthorID, secret),
	}
}

func sessionIDFromRequest(r *http.Request) (string, error) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return "", errors.New("admin session is missing")
	}

	return cookie.Value, nil
}

func (s *Service) countAdminCodes(ctx context.Context, account web.Account, client string) ([]held, *refusal, error) {
	_, emailKey, err := normalizeEmail(account.Email)
	if err != nil {
		return nil, nil, fmt.Errorf("read account address for authenticator limit: %w", err)
	}

	return s.count(ctx, actionTOTP, emailKey, client)
}

func (m *Management) beginEnrollment(ctx context.Context, accountID int64, sessionID, typed string) (string, bool, error) {
	tx, err := m.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("begin authenticator enrollment: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var (
		admin, blocked, authorized int
		active, pending, codeHash  []byte
		codeExpires, createdAt     sql.NullInt64
	)

	if err = tx.QueryRowContext(
		ctx,
		`SELECT accounts.is_admin, accounts.is_blocked, accounts.totp_secret, accounts.totp_pending_secret,
		accounts.admin_enrollment_hash, accounts.admin_enrollment_expires_at, sessions.admin_enrollment_authorized,
		sessions.created_at FROM accounts JOIN sessions ON sessions.account_id = accounts.id
		WHERE accounts.id = ? AND sessions.token_hash = ?`,
		accountID,
		hashToken(sessionID),
	).Scan(&admin, &blocked, &active, &pending, &codeHash, &codeExpires, &authorized, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}

		return "", false, fmt.Errorf("read authenticator enrollment: %w", err)
	}

	if admin != 1 || blocked == 1 || !createdAt.Valid || m.clock.Now().Sub(fromStored(createdAt.Int64)) >= adminHalfOpenLifetime {
		return "", false, nil
	}

	if authorized == 1 {
		if len(pending) == 0 {
			return "", false, errors.New("authorized enrollment has no pending secret")
		}

		secret, decryptErr := decryptTOTPSecret(m.key, accountID, pending)

		if decryptErr != nil {
			return "", false, decryptErr
		}

		return base32NoPadding(secret), true, nil
	}

	if len(active) != 0 || !codeExpires.Valid || !m.enrollmentCodeValid(codeHash, codeExpires.Int64, typed) {
		return "", false, nil
	}

	secret, encoded, err := generateTOTPSecret(m.dev)
	if err != nil {
		return "", false, err
	}

	sealed, err := encryptTOTPSecret(m.key, accountID, secret)
	if err != nil {
		return "", false, err
	}

	result, err := tx.ExecContext(
		ctx,
		`UPDATE accounts SET totp_pending_secret = ?, admin_enrollment_hash = NULL,
		admin_enrollment_expires_at = NULL WHERE id = ? AND is_admin = 1 AND is_blocked = 0
		AND admin_enrollment_hash = ? AND admin_enrollment_expires_at = ? AND totp_secret IS NULL`,
		sealed,
		accountID,
		codeHash,
		codeExpires.Int64,
	)
	if err != nil {
		return "", false, fmt.Errorf("store pending authenticator: %w", err)
	}

	if n, rowsErr := result.RowsAffected(); rowsErr != nil || n != 1 {
		return "", false, errors.Join(errTOTPRejected, rowsErr)
	}

	result, err = tx.ExecContext(
		ctx,
		`UPDATE sessions SET admin_enrollment_authorized = 1 WHERE token_hash = ? AND account_id = ?
		AND admin_totp_verified = 0 AND created_at > ?`,
		hashToken(sessionID),
		accountID,
		toStored(m.clock.Now().Add(-adminHalfOpenLifetime)),
	)
	if err != nil {
		return "", false, fmt.Errorf("authorize authenticator enrollment: %w", err)
	}

	if n, rowsErr := result.RowsAffected(); rowsErr != nil || n != 1 {
		return "", false, errors.Join(errSessionEnded, rowsErr)
	}

	if err = tx.Commit(); err != nil {
		return "", false, fmt.Errorf("finish authenticator enrollment: %w", err)
	}

	m.log.Info("authenticator enrollment started", "account", accountID)

	return encoded, true, nil
}

func base32NoPadding(secret []byte) string {
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
}

func (m *Management) pendingSecret(ctx context.Context, accountID int64) (string, error) {
	var sealed []byte
	err := m.db.DB().QueryRowContext(
		ctx,
		"SELECT totp_pending_secret FROM accounts WHERE id = ? AND is_admin = 1 AND is_blocked = 0",
		accountID,
	).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("pending authenticator setup is unavailable")
	}

	if err != nil {
		return "", fmt.Errorf("read pending authenticator: %w", err)
	}

	if len(sealed) == 0 {
		return "", errors.New("pending authenticator setup is unavailable")
	}

	secret, err := decryptTOTPSecret(m.key, accountID, sealed)
	if err != nil {
		return "", err
	}

	return base32NoPadding(secret), nil
}

func (m *Management) hasActiveTOTP(ctx context.Context, accountID int64) (bool, error) {
	var active int
	err := m.db.DB().QueryRowContext(
		ctx,
		"SELECT totp_secret IS NOT NULL FROM accounts WHERE id = ? AND is_admin = 1 AND is_blocked = 0",
		accountID,
	).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	return active == 1, err
}

func (m *Management) activeSecret(ctx context.Context, accountID int64) ([]byte, error) {
	var sealed []byte
	err := m.db.DB().QueryRowContext(
		ctx,
		"SELECT totp_secret FROM accounts WHERE id = ? AND is_admin = 1 AND is_blocked = 0",
		accountID,
	).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read authenticator: %w", err)
	}

	if len(sealed) == 0 {
		return nil, nil
	}

	secret, err := decryptTOTPSecret(m.key, accountID, sealed)

	return secret, err
}

func (m *Management) acceptTOTP(ctx context.Context, accountID int64, sessionID string, step int64, enrolling bool) (string, time.Time, error) {
	id, err := randomToken()
	if err != nil {
		return "", time.Time{}, err
	}

	csrf, err := randomToken()
	if err != nil {
		return "", time.Time{}, err
	}

	tx, err := m.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("begin authenticator acceptance: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var result sql.Result

	if enrolling {
		result, err = tx.ExecContext(
			ctx,
			`UPDATE accounts SET totp_secret = totp_pending_secret, totp_pending_secret = NULL, totp_last_step = ?,
			admin_enrollment_hash = NULL, admin_enrollment_expires_at = NULL WHERE id = ? AND is_admin = 1
			AND is_blocked = 0 AND totp_secret IS NULL AND totp_pending_secret IS NOT NULL
			AND (totp_last_step IS NULL OR totp_last_step < ?)`,
			step,
			accountID,
			step,
		)
	} else {
		result, err = tx.ExecContext(
			ctx,
			`UPDATE accounts SET totp_last_step = ? WHERE id = ? AND is_admin = 1 AND is_blocked = 0
			AND totp_secret IS NOT NULL AND (totp_last_step IS NULL OR totp_last_step < ?)`,
			step,
			accountID,
			step,
		)
	}

	if err != nil {
		return "", time.Time{}, fmt.Errorf("store accepted authenticator step: %w", err)
	}

	if n, rowsErr := result.RowsAffected(); rowsErr != nil || n != 1 {
		return "", time.Time{}, errors.Join(errTOTPRejected, rowsErr)
	}

	now := toStored(m.clock.Now())
	var createdAt int64
	err = tx.QueryRowContext(
		ctx,
		`UPDATE sessions SET token_hash = ?, csrf_token = ?, last_seen_at = ?, admin_totp_verified = 1,
		admin_enrollment_authorized = 0 WHERE token_hash = ? AND account_id = ? AND admin_totp_verified = 0
		AND created_at > ? RETURNING created_at`,
		hashToken(id),
		csrf,
		now,
		hashToken(sessionID),
		accountID,
		toStored(m.clock.Now().Add(-adminHalfOpenLifetime)),
	).Scan(&createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, errSessionEnded
	}

	if err != nil {
		return "", time.Time{}, fmt.Errorf("renew verified admin session: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return "", time.Time{}, fmt.Errorf("finish authenticator acceptance: %w", err)
	}

	return id, fromStored(createdAt).Add(adminAbsoluteLifetime), nil
}
