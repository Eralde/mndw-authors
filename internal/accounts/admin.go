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
	"github.com/eralde/mndw-authors/internal/jobs"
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
	// JobsDir is the folder of the build jobs' files. Deleting an account removes the folders of its builds there.
	JobsDir string
}

// Management applies account role, block, delete, export, and authenticator operations.
type Management struct {
	db    *store.Store
	clock clock.Clock
	log   *slog.Logger
	key   []byte
	dev   bool
	jobs  string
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

	management := &Management{db: opts.Store, clock: opts.Clock, log: opts.Logger, key: key, dev: opts.Dev, jobs: opts.JobsDir}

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

	builds, err := removeSubmissions(ctx, tx, account.id)
	if err != nil {
		return account.id, err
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

	// An archive check may still be writing a checked copy while account deletion removes the job folders.
	if m.jobs != "" {
		if err = jobs.RemoveFiles(m.jobs, builds); err != nil {
			return account.id, fmt.Errorf("the account is deleted, but these files of its builds are left: %w", err)
		}
	}

	return account.id, nil
}

// removeSubmissions deletes the account's submissions and the build jobs they own (rows, logs, snapshots, archives),
// also a job that is running: its builder finds no lease at the next heartbeat and stops. It returns the job numbers,
// whose folders the caller removes after the commit. A job that no submission owns (one an operator queued) is not
// touched.
func removeSubmissions(ctx context.Context, tx *sql.Tx, accountID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT job_id FROM plugin_submissions WHERE account_id = ? ORDER BY id", accountID)
	if err != nil {
		return nil, fmt.Errorf("read the builds of the account: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var ids []int64

	for rows.Next() {
		var id int64

		if err = rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read the builds of the account: %w", err)
		}

		ids = append(ids, id)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("read the builds of the account: %w", err)
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM plugin_submissions WHERE account_id = ?", accountID); err != nil {
		return nil, fmt.Errorf("remove the submissions of the account: %w", err)
	}

	if err = jobs.DeleteIn(ctx, tx, ids); err != nil {
		return nil, fmt.Errorf("remove the build jobs of the account: %w", err)
	}

	return ids, nil
}

type accountExport struct {
	Account             exportedAccount              `json:"account"`
	Sessions            []exportedSession            `json:"sessions"`
	SignupLinks         []exportedSignupLink         `json:"signup_links"`
	ResetLinks          []exportedResetLink          `json:"reset_links"`
	RequestLimits       []exportedRequestLimit       `json:"request_limits"`
	PluginRegistrations []exportedPluginRegistration `json:"plugin_registrations"`
	PluginSubmissions   []exportedPluginSubmission   `json:"plugin_submissions"`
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

// exportedPluginSubmission is a version the account submitted with the build that belongs to it. The build's log and
// files are not in the export: the log is shown on the submission's page and the files are the author's own build; the
// export lists what the service keeps and how large it is.
type exportedPluginSubmission struct {
	ID             int64         `json:"id" db:"id"`
	RegistrationID *int64        `json:"plugin_registration_id,omitempty" db:"registration_id"`
	PluginName     string        `json:"plugin_name" db:"plugin_name"`
	SourceURL      string        `json:"source_url" db:"source_url"`
	Folder         string        `json:"folder" db:"folder"`
	License        string        `json:"license" db:"license"`
	Tag            string        `json:"tag" db:"tag"`
	Language       string        `json:"letter_language" db:"lang"`
	JobID          int64         `json:"build_job_id" db:"job_id"`
	CreatedAt      int64         `json:"created_at_unix_microseconds" db:"created_at"`
	Outcome        string        `json:"outcome,omitempty" db:"outcome"`
	ClosedAt       *int64        `json:"closed_at_unix_microseconds,omitempty" db:"closed_at"`
	CheckState     string        `json:"check_state,omitempty" db:"check_state"`
	CheckCode      string        `json:"check_code,omitempty" db:"check_code"`
	CheckedVersion string        `json:"checked_version,omitempty" db:"check_version"`
	CheckLevel     string        `json:"check_level,omitempty" db:"check_level"`
	DecisionReason string        `json:"decision_reason,omitempty" db:"decision_reason"`
	DecisionHash   string        `json:"decision_archives_hash,omitempty" db:"decision_hash"`
	Build          exportedBuild `json:"build"`
}

type exportedBuild struct {
	ID             int64                  `json:"id" db:"id"`
	State          string                 `json:"state" db:"state"`
	CreatedAt      int64                  `json:"created_at_unix_microseconds" db:"created_at"`
	Attempts       int                    `json:"attempts" db:"attempts"`
	FinishedAt     *int64                 `json:"finished_at_unix_microseconds,omitempty" db:"finished_at"`
	Stage          string                 `json:"stage,omitempty" db:"stage"`
	Commit         string                 `json:"commit,omitempty" db:"commit_sha"`
	ErrorCode      string                 `json:"error_code,omitempty" db:"error_code"`
	LogSize        int64                  `json:"log_size_bytes" db:"log_size"`
	LogTruncated   bool                   `json:"log_start_missing" db:"log_truncated"`
	SnapshotSize   int64                  `json:"snapshot_size_bytes" db:"snapshot_size"`
	SnapshotSHA256 string                 `json:"snapshot_sha256,omitempty" db:"snapshot_sha256"`
	PluginName     string                 `json:"built_plugin_name,omitempty" db:"plugin_name"`
	PluginVersion  string                 `json:"built_plugin_version,omitempty" db:"plugin_version"`
	Archives       []exportedBuildArchive `json:"archives"`
}

type exportedBuildArchive struct {
	Target string `json:"target" db:"target"`
	Size   int64  `json:"size_bytes" db:"size"`
	SHA256 string `json:"sha256" db:"sha256"`
}

// buildJobOmitted are the columns of a build job that are the queue's own state and say nothing about the account.
var buildJobOmitted = []string{
	"previous_job_id", "lease_hash", "lease_expires_at", "attempt_started_at", "diffed", "patch_size", "patch_truncated",
	"lock_size", "lock_truncated",
}

var baseAccountExportOmissions = slices.Concat(accountExportOmissionRows, buildJobOmissions())

func buildJobOmissions() []omittedExportField {
	omissions := []omittedExportField{
		{"plugin_submissions", "account_id", "the submission is already included under this account"},
		{"plugin_submissions", "decided_by", "the account of another person: the author is told only that an administrator decided"},
		{"build_archives", "job_id", "the archive is already included under its build"},
		{"build_jobs", "source_url", "the same address as the submission's own copy"},
		{"build_jobs", "tag", "the same tag as the submission's own copy"},
		{"build_jobs", "folder", "the same folder as the submission's own copy"},
		{"build_jobs", "files", "the log, snapshot, changes, entry and archives are files in the jobs folder: the export names their sizes, not their bytes"},
	}

	for _, column := range buildJobOmitted {
		omissions = append(omissions, omittedExportField{
			Table:  "build_jobs",
			Field:  column,
			Reason: "the queue's own state (lease, difference to a previous build), not account data",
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
		PluginSubmissions:   []exportedPluginSubmission{},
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

	if err = m.appendExportSubmissions(ctx, account.id, &export); err != nil {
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

func (m *Management) appendExportSubmissions(ctx context.Context, accountID int64, export *accountExport) error {
	rows, err := m.db.DB().QueryContext(
		ctx,
		`SELECT s.id, s.registration_id, s.plugin_name, s.source_url, s.folder, s.license, s.tag, s.lang, s.job_id,
			s.created_at, COALESCE(s.outcome, ''), s.closed_at, s.check_state, s.check_code, s.check_version, s.check_level,
			s.decision_reason, s.decision_hash, j.id, j.state, j.created_at, j.attempts, j.finished_at, j.stage, j.commit_sha,
			j.error_code, j.log_size, j.log_truncated, j.snapshot_size, j.snapshot_sha256, j.plugin_name, j.plugin_version
		FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id WHERE s.account_id = ? ORDER BY s.id`,
		accountID,
	)
	if err != nil {
		return fmt.Errorf("read plugin submissions for export: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			sub                  exportedPluginSubmission
			registration, closed sql.NullInt64
			finished             sql.NullInt64
			logTruncated         int
		)

		b := &sub.Build

		if err = rows.Scan(&sub.ID, &registration, &sub.PluginName, &sub.SourceURL, &sub.Folder, &sub.License, &sub.Tag,
			&sub.Language, &sub.JobID, &sub.CreatedAt, &sub.Outcome, &closed, &sub.CheckState, &sub.CheckCode,
			&sub.CheckedVersion, &sub.CheckLevel, &sub.DecisionReason, &sub.DecisionHash, &b.ID, &b.State,
			&b.CreatedAt, &b.Attempts, &finished, &b.Stage, &b.Commit, &b.ErrorCode, &b.LogSize, &logTruncated,
			&b.SnapshotSize, &b.SnapshotSHA256, &b.PluginName, &b.PluginVersion); err != nil {
			return fmt.Errorf("read plugin submissions for export: %w", err)
		}

		if registration.Valid {
			sub.RegistrationID = &registration.Int64
		}

		if closed.Valid {
			sub.ClosedAt = &closed.Int64
		}

		if finished.Valid {
			b.FinishedAt = &finished.Int64
		}

		b.LogTruncated = logTruncated == 1
		b.Archives = []exportedBuildArchive{}
		export.PluginSubmissions = append(export.PluginSubmissions, sub)
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("read plugin submissions for export: %w", err)
	}

	_ = rows.Close()

	for i := range export.PluginSubmissions {
		build := &export.PluginSubmissions[i].Build

		archives, queryErr := m.db.DB().QueryContext(ctx, "SELECT target, size, sha256 FROM build_archives WHERE job_id = ? ORDER BY target", build.ID)

		if queryErr != nil {
			return fmt.Errorf("read build archives for export: %w", queryErr)
		}

		for archives.Next() {
			var archive exportedBuildArchive

			if err = archives.Scan(&archive.Target, &archive.Size, &archive.SHA256); err != nil {
				_ = archives.Close()

				return fmt.Errorf("read build archives for export: %w", err)
			}

			build.Archives = append(build.Archives, archive)
		}

		if err = archives.Err(); err != nil {
			_ = archives.Close()

			return fmt.Errorf("read build archives for export: %w", err)
		}

		_ = archives.Close()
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
