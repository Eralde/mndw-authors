package accounts

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/store"
)

const enrollmentLifetime = 24 * time.Hour

// ManagementOptions holds what server-side account commands need.
type ManagementOptions struct {
	Store   *store.Store
	Clock   clock.Clock
	Logger  *slog.Logger
	TOTPKey []byte
	Dev     bool
}

// Management applies account role, block, delete, export, and authenticator operations.
type Management struct {
	db    *store.Store
	clock clock.Clock
	log   *slog.Logger
	key   []byte
	dev   bool
}

// NewManagement builds account operations for the server command and request handlers.
func NewManagement(opts ManagementOptions) (*Management, error) {
	if opts.Store == nil || opts.Clock == nil || opts.Logger == nil {
		return nil, errors.New("accounts: a store, clock and logger are required")
	}

	key := append([]byte(nil), opts.TOTPKey...)

	if opts.Dev {
		key = []byte(devTOTPKey)
	}

	if len(key) != 0 && len(key) != 32 {
		return nil, errors.New("accounts: authenticator encryption key must be 32 bytes")
	}

	if !opts.Dev && len(key) != 0 && subtle.ConstantTimeCompare(key, []byte(devTOTPKey)) == 1 {
		return nil, errors.New("accounts: ADMIN_TOTP_KEY must not use the development key")
	}

	management := &Management{db: opts.Store, clock: opts.Clock, log: opts.Logger, key: key, dev: opts.Dev}

	if err := management.logUnreadableTOTPSecrets(context.Background()); err != nil {
		return nil, err
	}

	return management, nil
}

func (m *Management) logUnreadableTOTPSecrets(ctx context.Context) error {
	if len(m.key) == 0 {
		return nil
	}

	rows, err := m.db.DB().QueryContext(
		ctx,
		"SELECT id, totp_secret, totp_pending_secret FROM accounts WHERE is_admin = 1 AND (totp_secret IS NOT NULL OR totp_pending_secret IS NOT NULL)",
	)
	if err != nil {
		return fmt.Errorf("check stored authenticator secrets: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var accountID int64
		var active, pending []byte

		if err = rows.Scan(&accountID, &active, &pending); err != nil {
			return fmt.Errorf("check stored authenticator secrets: %w", err)
		}

		for name, sealed := range map[string][]byte{"active": active, "pending": pending} {
			if len(sealed) == 0 {
				continue
			}

			if _, err = decryptTOTPSecret(m.key, accountID, sealed); err != nil {
				m.log.Error("stored authenticator secret cannot be opened", "account", accountID, "secret", name)
			}
		}
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("check stored authenticator secrets: %w", err)
	}

	return nil
}

type managedAccount struct {
	id       int64
	email    string
	emailKey string
	authorID string
	admin    bool
	blocked  bool
}

type accountQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (m *Management) findAccount(ctx context.Context, q accountQueryer, target string) (managedAccount, error) {
	target = strings.TrimSpace(target)
	var emailKey, authorID string

	if strings.Contains(target, "@") {
		_, emailKey, _ = normalizeEmail(target)
	} else {
		authorID = target
	}

	var account managedAccount
	var email sql.NullString
	var key sql.NullString
	var admin, blocked int

	err := q.QueryRowContext(
		ctx,
		`SELECT id, email, email_key, author_id, is_admin, is_blocked FROM accounts
		WHERE (? <> '' AND email_key = ?) OR (? <> '' AND author_id = ?)`,
		emailKey,
		emailKey,
		authorID,
		authorID,
	).Scan(&account.id, &email, &key, &account.authorID, &admin, &blocked)
	if errors.Is(err, sql.ErrNoRows) {
		return managedAccount{}, errors.New("account not found")
	}

	if err != nil {
		return managedAccount{}, fmt.Errorf("look up account: %w", err)
	}

	account.email = email.String
	account.emailKey = key.String
	account.admin = admin == 1
	account.blocked = blocked == 1

	return account, nil
}

// LookupID returns the account number for logging without returning its address.
func (m *Management) LookupID(ctx context.Context, target string) (int64, error) {
	account, err := m.findAccount(ctx, m.db.DB(), target)

	return account.id, err
}

// LookupEmail returns the current address for the account deletion prompt.
func (m *Management) LookupEmail(ctx context.Context, target string) (string, error) {
	account, err := m.findAccount(ctx, m.db.DB(), target)
	if err != nil {
		return "", err
	}

	if account.email == "" {
		return "", errors.New("account has no address")
	}

	return account.email, nil
}

func (m *Management) requireKey() error {
	if len(m.key) != 32 {
		return errors.New("set ADMIN_TOTP_KEY in the mode-0600 secrets file before granting or resetting an administrator")
	}

	return nil
}

func (m *Management) beginAdminChange(ctx context.Context, target, operation string) (*sql.Tx, managedAccount, error) {
	tx, err := m.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, managedAccount{}, fmt.Errorf("begin %s: %w", operation, err)
	}

	account, err := m.findAccount(ctx, tx, target)
	if err != nil {
		_ = tx.Rollback()

		return nil, managedAccount{}, err
	}

	return tx, account, nil
}

func (m *Management) finishAdminChange(ctx context.Context, tx *sql.Tx, accountID int64, operation string, after func(*sql.Tx) error) error {
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE account_id = ?", accountID); err != nil {
		return fmt.Errorf("end account sessions: %w", err)
	}

	if after != nil {
		if err := after(tx); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish %s: %w", operation, err)
	}

	return nil
}

// GrantAdmin grants the role and returns the one-use code needed to begin authenticator enrollment.
func (m *Management) GrantAdmin(ctx context.Context, target string) (int64, string, error) {
	if err := m.requireKey(); err != nil {
		return 0, "", err
	}

	code, codeHash, err := newEnrollmentCode()
	if err != nil {
		return 0, "", err
	}

	tx, account, err := m.beginAdminChange(ctx, target, "admin grant")
	if err != nil {
		return 0, "", err
	}

	defer func() { _ = tx.Rollback() }()

	if account.emailKey == "" {
		return account.id, "", errors.New("a deleted account cannot be granted admin access")
	}

	if account.blocked {
		return account.id, "", errors.New("a blocked account cannot be granted admin access")
	}

	if account.admin {
		return account.id, "", errors.New("account is already an administrator; use admin reset-totp")
	}

	_, err = tx.ExecContext(
		ctx,
		`UPDATE accounts SET is_admin = 1, totp_secret = NULL, totp_pending_secret = NULL, totp_last_step = NULL,
		admin_enrollment_hash = ?, admin_enrollment_expires_at = ? WHERE id = ? AND email_key IS NOT NULL AND is_blocked = 0`,
		codeHash,
		toStored(m.clock.Now().Add(enrollmentLifetime)),
		account.id,
	)
	if err != nil {
		return account.id, "", fmt.Errorf("grant admin role: %w", err)
	}

	if err = m.finishAdminChange(ctx, tx, account.id, "admin grant", nil); err != nil {
		return account.id, "", err
	}

	return account.id, code, nil
}

// RevokeAdmin removes the role and ends every session.
func (m *Management) RevokeAdmin(ctx context.Context, target string) (int64, error) {
	tx, account, err := m.beginAdminChange(ctx, target, "admin revoke")
	if err != nil {
		return 0, err
	}

	defer func() { _ = tx.Rollback() }()

	if !account.admin {
		return account.id, errors.New("account is not an administrator")
	}

	if _, err = tx.ExecContext(
		ctx,
		`UPDATE accounts SET is_admin = 0, totp_secret = NULL, totp_pending_secret = NULL, totp_last_step = NULL,
		admin_enrollment_hash = NULL, admin_enrollment_expires_at = NULL WHERE id = ?`,
		account.id,
	); err != nil {
		return account.id, fmt.Errorf("revoke admin role: %w", err)
	}

	if err = m.finishAdminChange(ctx, tx, account.id, "admin revoke", nil); err != nil {
		return account.id, err
	}

	return account.id, nil
}

// ResetTOTP clears authenticator enrollment, ends every session, and returns a fresh one-use enrollment code.
func (m *Management) ResetTOTP(ctx context.Context, target string) (int64, string, error) {
	if err := m.requireKey(); err != nil {
		return 0, "", err
	}

	code, codeHash, err := newEnrollmentCode()
	if err != nil {
		return 0, "", err
	}

	tx, account, err := m.beginAdminChange(ctx, target, "authenticator reset")
	if err != nil {
		return 0, "", err
	}

	defer func() { _ = tx.Rollback() }()

	if !account.admin || account.emailKey == "" {
		return account.id, "", errors.New("account is not an active administrator")
	}

	if _, err = tx.ExecContext(
		ctx,
		`UPDATE accounts SET totp_secret = NULL, totp_pending_secret = NULL, totp_last_step = NULL,
		admin_enrollment_hash = ?, admin_enrollment_expires_at = ? WHERE id = ?`,
		codeHash,
		toStored(m.clock.Now().Add(enrollmentLifetime)),
		account.id,
	); err != nil {
		return account.id, "", fmt.Errorf("reset authenticator: %w", err)
	}

	if err = m.finishAdminChange(ctx, tx, account.id, "authenticator reset", func(tx *sql.Tx) error {
		if _, queryErr := tx.ExecContext(ctx, "DELETE FROM request_limits WHERE rule = 'totp-account-day' AND key = ?", account.emailKey); queryErr != nil {
			return fmt.Errorf("clear authenticator limits: %w", queryErr)
		}

		return nil
	}); err != nil {
		return account.id, "", err
	}

	return account.id, code, nil
}

// BlockAccount blocks sign-in and ends every session.
func (m *Management) BlockAccount(ctx context.Context, target string) (int64, error) {
	return m.setBlocked(ctx, target, true)
}

// UnblockAccount allows sign-in again and leaves the account signed out.
func (m *Management) UnblockAccount(ctx context.Context, target string) (int64, error) {
	return m.setBlocked(ctx, target, false)
}

func (m *Management) setBlocked(ctx context.Context, target string, blocked bool) (int64, error) {
	tx, err := m.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin account block change: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	account, err := m.findAccount(ctx, tx, target)
	if err != nil {
		return 0, err
	}

	if account.emailKey == "" {
		return account.id, errors.New("a deleted account cannot be blocked or unblocked")
	}

	value := 0

	if blocked {
		value = 1
	}

	if _, err = tx.ExecContext(ctx, "UPDATE accounts SET is_blocked = ? WHERE id = ?", value, account.id); err != nil {
		return account.id, fmt.Errorf("change account block: %w", err)
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE account_id = ?", account.id); err != nil {
		return account.id, fmt.Errorf("end account sessions: %w", err)
	}

	if blocked {
		if _, err = tx.ExecContext(ctx, "DELETE FROM reset_links WHERE account_id = ?", account.id); err != nil {
			return account.id, fmt.Errorf("end account reset links: %w", err)
		}
	}

	if err = tx.Commit(); err != nil {
		return account.id, fmt.Errorf("finish account block change: %w", err)
	}

	return account.id, nil
}

// DeleteAccount removes private account data but preserves the author id and public display name.
func (m *Management) DeleteAccount(ctx context.Context, target string) (int64, error) {
	tx, err := m.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin account deletion: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	account, err := m.findAccount(ctx, tx, target)
	if err != nil {
		return 0, err
	}

	if account.emailKey == "" {
		return account.id, errors.New("account has already been deleted")
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE account_id = ?", account.id); err != nil {
		return account.id, fmt.Errorf("end account sessions: %w", err)
	}

	for _, query := range []struct {
		name string
		sql  string
		args []any
	}{
		{"reset links", "DELETE FROM reset_links WHERE account_id = ?", []any{account.id}},
		{"sign-up links", "DELETE FROM signup_links WHERE email_key = ?", []any{account.emailKey}},
	} {
		if _, err = tx.ExecContext(ctx, query.sql, query.args...); err != nil {
			return account.id, fmt.Errorf("remove %s: %w", query.name, err)
		}
	}

	if _, err = tx.ExecContext(
		ctx,
		"DELETE FROM plugin_registrations WHERE account_id = ? AND approved_at IS NULL",
		account.id,
	); err != nil {
		return account.id, fmt.Errorf("remove unapproved plugin registrations: %w", err)
	}

	predicate, args, err := accountLimitPredicate(account.emailKey, rules)
	if err != nil {
		return account.id, err
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM request_limits WHERE "+predicate, args...); err != nil {
		return account.id, fmt.Errorf("remove address counters: %w", err)
	}

	if _, err = tx.ExecContext(
		ctx,
		`UPDATE accounts SET email = NULL, email_key = NULL, password_hash = NULL, is_admin = 0, is_blocked = 0,
		totp_secret = NULL, totp_pending_secret = NULL, totp_last_step = NULL,
		admin_enrollment_hash = NULL, admin_enrollment_expires_at = NULL WHERE id = ?`,
		account.id,
	); err != nil {
		return account.id, fmt.Errorf("remove account credentials: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return account.id, fmt.Errorf("finish account deletion: %w", err)
	}

	return account.id, nil
}

type accountExport struct {
	Account             exportedAccount              `json:"account"`
	Sessions            []exportedSession            `json:"sessions"`
	SignupLinks         []exportedSignupLink         `json:"signup_links"`
	ResetLinks          []exportedResetLink          `json:"reset_links"`
	RequestLimits       []exportedRequestLimit       `json:"request_limits"`
	PluginRegistrations []exportedPluginRegistration `json:"plugin_registrations"`
	Omitted             []omittedExportField         `json:"omitted_fields"`
}

type exportedAccount struct {
	ID                   int64  `json:"id" db:"id"`
	Email                string `json:"email,omitempty" db:"email"`
	EmailKey             string `json:"email_key,omitempty" db:"email_key"`
	DisplayName          string `json:"display_name" db:"display_name"`
	DisplayNameKey       string `json:"display_name_key" db:"display_name_key"`
	AuthorID             string `json:"author_id" db:"author_id"`
	Admin                bool   `json:"admin" db:"is_admin"`
	Blocked              bool   `json:"blocked" db:"is_blocked"`
	CreatedAt            int64  `json:"created_at_unix_microseconds" db:"created_at"`
	TOTPLastAcceptedStep *int64 `json:"totp_last_accepted_step,omitempty" db:"totp_last_step"`
	EnrollmentExpiresAt  *int64 `json:"enrollment_expires_at_unix_microseconds,omitempty" db:"admin_enrollment_expires_at"`
}

type exportedSession struct {
	CreatedAt            int64 `json:"created_at_unix_microseconds" db:"created_at"`
	LastSeenAt           int64 `json:"last_seen_at_unix_microseconds" db:"last_seen_at"`
	AdminTOTPVerified    bool  `json:"admin_totp_verified" db:"admin_totp_verified"`
	EnrollmentAuthorized bool  `json:"enrollment_authorized" db:"admin_enrollment_authorized"`
}

type exportedSignupLink struct {
	Email     string `json:"email" db:"email"`
	ExpiresAt int64  `json:"expires_at_unix_microseconds" db:"expires_at"`
}

type exportedResetLink struct {
	ExpiresAt int64 `json:"expires_at_unix_microseconds" db:"expires_at"`
}

type exportedRequestLimit struct {
	Rule       string `json:"rule" db:"rule"`
	Key        string `json:"key" db:"key"`
	Count      int    `json:"count" db:"count"`
	WindowEnds int64  `json:"window_ends_at_unix_microseconds" db:"window_ends_at"`
	Logged     bool   `json:"refusal_logged" db:"logged"`
}

type exportedPluginRegistration struct {
	ID         int64  `json:"id" db:"id"`
	Name       string `json:"name" db:"name"`
	SourceURL  string `json:"source_url" db:"source_url"`
	Folder     string `json:"folder" db:"folder"`
	License    string `json:"license" db:"license"`
	CreatedAt  int64  `json:"created_at_unix_microseconds" db:"created_at"`
	UpdatedAt  int64  `json:"updated_at_unix_microseconds" db:"updated_at"`
	ApprovedAt *int64 `json:"approved_at_unix_microseconds,omitempty" db:"approved_at"`
}

type omittedExportField struct {
	Table  string `json:"table"`
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// buildJobColumns are the columns of the build queue. A job holds no account: it names a repository and a tag and
// nothing that identifies a person beyond the address of the repository, which the registration (exported with its
// account) already holds. The submission that refers to a job is the owner of that link.
var buildJobColumns = []string{
	"id", "state", "source_url", "tag", "folder", "previous_job_id", "created_at", "attempts", "lease_hash",
	"lease_expires_at", "attempt_started_at", "finished_at", "stage", "commit_sha", "error_code", "log_size",
	"log_truncated", "snapshot_size", "snapshot_sha256", "diffed", "patch_size", "patch_truncated", "lock_size",
	"lock_truncated", "plugin_name", "plugin_version",
}

// buildArchiveColumns are the columns of the archives a build left: a target, a size and a digest of a file, no person.
var buildArchiveColumns = []string{"job_id", "target", "size", "sha256"}

var baseAccountExportOmissions = slices.Concat(accountExportOmissionRows, buildJobOmissions())

func buildJobOmissions() []omittedExportField {
	omissions := make([]omittedExportField, 0, len(buildJobColumns)+len(buildArchiveColumns))

	for _, column := range buildJobColumns {
		omissions = append(omissions, omittedExportField{
			Table:  "build_jobs",
			Field:  column,
			Reason: "a build job holds no account; the submission that refers to it is exported with its own account",
		})
	}

	for _, column := range buildArchiveColumns {
		omissions = append(omissions, omittedExportField{
			Table:  "build_archives",
			Field:  column,
			Reason: "an archive of a build job holds no account; the submission that refers to the job is exported with its own account",
		})
	}

	return omissions
}

var accountExportOmissionRows = []omittedExportField{
	{"accounts", "password_hash", "password verifier is a credential, not account content"},
	{"accounts", "totp_secret", "authenticator seed is a credential"},
	{"accounts", "totp_pending_secret", "unconfirmed authenticator seed is a credential"},
	{"accounts", "admin_enrollment_hash", "one-use enrollment credential is stored only as a hash"},
	{"sessions", "token_hash", "session credential is stored only as a hash"},
	{"sessions", "account_id", "the session is already included under this account"},
	{"sessions", "csrf_token", "request credential"},
	{"signup_links", "token_hash", "sign-up link credential is stored only as a hash"},
	{"signup_links", "email_key", "the account section already contains the normalized address"},
	{"reset_links", "token_hash", "password-reset link credential is stored only as a hash"},
	{"reset_links", "account_id", "the link is already included under this account"},
	{"plugin_registrations", "account_id", "the registration is already included under this account"},
	{"plugin_registrations", "name_fold", "the folded name is derived from the plugin name"},
	{"schema_migrations", "version", "schema history is service metadata, not account data"},
	{"schema_migrations", "name", "schema history is service metadata, not account data"},
}

func accountExportOmissions() []omittedExportField {
	omissions := append([]omittedExportField(nil), baseAccountExportOmissions...)

	for _, current := range rules {
		if reason := accountlessLimitRules[current.name]; reason != "" {
			omissions = append(omissions, omittedExportField{
				Table:  "request_limits",
				Field:  "rule:" + current.name,
				Reason: reason,
			})
		}
	}

	return omissions
}

// ExportAccount returns known service data for an account, naming each intentionally omitted credential field.
func (m *Management) ExportAccount(ctx context.Context, target string) (int64, []byte, error) {
	account, err := m.findAccount(ctx, m.db.DB(), target)
	if err != nil {
		return 0, nil, err
	}

	var record exportedAccount
	var email, emailKey sql.NullString
	var isAdmin, isBlocked int
	var lastStep, enrollmentExpires sql.NullInt64
	err = m.db.DB().QueryRowContext(
		ctx,
		`SELECT id, email, email_key, display_name, display_name_key, author_id, is_admin, is_blocked, created_at,
		totp_last_step, admin_enrollment_expires_at FROM accounts WHERE id = ?`,
		account.id,
	).Scan(
		&record.ID,
		&email,
		&emailKey,
		&record.DisplayName,
		&record.DisplayNameKey,
		&record.AuthorID,
		&isAdmin,
		&isBlocked,
		&record.CreatedAt,
		&lastStep,
		&enrollmentExpires,
	)
	if err != nil {
		return account.id, nil, fmt.Errorf("read account for export: %w", err)
	}

	record.Email = email.String
	record.EmailKey = emailKey.String
	record.Admin = isAdmin == 1
	record.Blocked = isBlocked == 1

	if lastStep.Valid {
		record.TOTPLastAcceptedStep = &lastStep.Int64
	}

	if enrollmentExpires.Valid {
		record.EnrollmentExpiresAt = &enrollmentExpires.Int64
	}

	export := accountExport{
		Account:             record,
		Sessions:            []exportedSession{},
		SignupLinks:         []exportedSignupLink{},
		ResetLinks:          []exportedResetLink{},
		RequestLimits:       []exportedRequestLimit{},
		PluginRegistrations: []exportedPluginRegistration{},
		Omitted:             accountExportOmissions(),
	}

	if err = m.appendExportSessions(ctx, account.id, &export); err != nil {
		return account.id, nil, err
	}

	if err = m.appendExportLinks(ctx, account, &export); err != nil {
		return account.id, nil, err
	}

	if err = m.appendExportLimits(ctx, account, &export); err != nil {
		return account.id, nil, err
	}

	if err = m.appendExportPluginRegistrations(ctx, account.id, &export); err != nil {
		return account.id, nil, err
	}

	var out bytes.Buffer
	encoder := json.NewEncoder(&out)

	encoder.SetIndent("", "  ")

	if err = encoder.Encode(export); err != nil {
		return account.id, nil, fmt.Errorf("encode account export: %w", err)
	}

	return account.id, out.Bytes(), nil
}

func (m *Management) appendExportSessions(ctx context.Context, accountID int64, export *accountExport) error {
	rows, err := m.db.DB().QueryContext(
		ctx,
		`SELECT created_at, last_seen_at, admin_totp_verified, admin_enrollment_authorized
		FROM sessions WHERE account_id = ? ORDER BY created_at, last_seen_at`,
		accountID,
	)
	if err != nil {
		return fmt.Errorf("read account sessions for export: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var session exportedSession
		var verified, authorized int

		if err = rows.Scan(&session.CreatedAt, &session.LastSeenAt, &verified, &authorized); err != nil {
			return fmt.Errorf("read account sessions for export: %w", err)
		}

		session.AdminTOTPVerified = verified == 1
		session.EnrollmentAuthorized = authorized == 1
		export.Sessions = append(export.Sessions, session)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("read account sessions for export: %w", err)
	}

	return nil
}

func (m *Management) appendExportLinks(ctx context.Context, account managedAccount, export *accountExport) error {
	if account.emailKey != "" {
		rows, err := m.db.DB().QueryContext(
			ctx,
			"SELECT email, expires_at FROM signup_links WHERE email_key = ? ORDER BY expires_at",
			account.emailKey,
		)
		if err != nil {
			return fmt.Errorf("read sign-up links for export: %w", err)
		}

		for rows.Next() {
			var link exportedSignupLink

			if err = rows.Scan(&link.Email, &link.ExpiresAt); err != nil {
				_ = rows.Close()

				return fmt.Errorf("read sign-up links for export: %w", err)
			}

			export.SignupLinks = append(export.SignupLinks, link)
		}

		if err = rows.Err(); err != nil {
			_ = rows.Close()

			return fmt.Errorf("read sign-up links for export: %w", err)
		}

		if err = rows.Close(); err != nil {
			return fmt.Errorf("read sign-up links for export: %w", err)
		}
	}

	rows, err := m.db.DB().QueryContext(
		ctx,
		"SELECT expires_at FROM reset_links WHERE account_id = ? ORDER BY expires_at",
		account.id,
	)
	if err != nil {
		return fmt.Errorf("read reset links for export: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var link exportedResetLink

		if err = rows.Scan(&link.ExpiresAt); err != nil {
			return fmt.Errorf("read reset links for export: %w", err)
		}

		export.ResetLinks = append(export.ResetLinks, link)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("read reset links for export: %w", err)
	}

	return nil
}

func (m *Management) appendExportLimits(ctx context.Context, account managedAccount, export *accountExport) error {
	predicate, args, err := accountLimitPredicate(account.emailKey, rules)
	if err != nil {
		return err
	}

	rows, err := m.db.DB().QueryContext(
		ctx,
		"SELECT rule, key, count, window_ends_at, logged FROM request_limits WHERE "+predicate+" ORDER BY rule, key",
		args...,
	)
	if err != nil {
		return fmt.Errorf("read account limits for export: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var limit exportedRequestLimit
		var logged int

		if err = rows.Scan(&limit.Rule, &limit.Key, &limit.Count, &limit.WindowEnds, &logged); err != nil {
			return fmt.Errorf("read account limits for export: %w", err)
		}

		limit.Logged = logged == 1
		export.RequestLimits = append(export.RequestLimits, limit)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("read account limits for export: %w", err)
	}

	return nil
}

func (m *Management) appendExportPluginRegistrations(ctx context.Context, accountID int64, export *accountExport) error {
	rows, err := m.db.DB().QueryContext(
		ctx,
		`SELECT id, name, source_url, folder, license, created_at, updated_at, approved_at
		FROM plugin_registrations WHERE account_id = ? ORDER BY id`,
		accountID,
	)
	if err != nil {
		return fmt.Errorf("read plugin registrations for export: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var plugin exportedPluginRegistration
		var approvedAt sql.NullInt64

		if err = rows.Scan(
			&plugin.ID,
			&plugin.Name,
			&plugin.SourceURL,
			&plugin.Folder,
			&plugin.License,
			&plugin.CreatedAt,
			&plugin.UpdatedAt,
			&approvedAt,
		); err != nil {
			return fmt.Errorf("read plugin registrations for export: %w", err)
		}

		if approvedAt.Valid {
			plugin.ApprovedAt = &approvedAt.Int64
		}

		export.PluginRegistrations = append(export.PluginRegistrations, plugin)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("read plugin registrations for export: %w", err)
	}

	return nil
}

func (m *Management) enrollmentCodeValid(stored []byte, expires int64, typed string) bool {
	if len(stored) != 32 || toStored(m.clock.Now()) >= expires {
		return false
	}

	return subtle.ConstantTimeCompare(stored, hashEnrollmentCode(typed)) == 1
}

func (m *Management) logAcceptedAdminSignIn(accountID int64) {
	m.log.Info("admin sign-in accepted", "account", accountID)
}

func storedStep(now time.Time) int64 {
	return now.Unix() / int64(totpPeriod.Seconds())
}
