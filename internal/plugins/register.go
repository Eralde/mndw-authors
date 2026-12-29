package plugins

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/store"
	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw/daemon/contracts-go/repository"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	nameHoldLifetime = 30 * 24 * time.Hour
	maxRegistrations = 10

	// openSubmission is true for a registration whose plugin has a submission in progress. Such a registration is never
	// treated as expired and never removed: a build must not lose its name half way.
	openSubmission = "EXISTS (SELECT 1 FROM plugin_submissions o WHERE o.registration_id = plugin_registrations.id AND o.outcome IS NULL)"

	// liveRows keeps out the unapproved rows whose 30 days have passed and that no submission holds. Reading and
	// changing use it, so a name is free by the clock whether or not a registration has removed the row yet; only
	// create removes expired rows. The placeholder is the cutoff: now minus nameHoldLifetime. The columns carry the
	// table's name, so a query that joins another table can use it.
	liveRows = "(plugin_registrations.approved_at IS NOT NULL OR plugin_registrations.created_at > ? OR " + openSubmission + ")"
)

var (
	ErrRegistrationLimit = errors.New("plugin registration limit reached")
	ErrNotFound          = errors.New("plugin registration not found")
	ErrNameApproved      = errors.New("plugin name has an approved version")
)

// Options is what the plugin registration pages need from the service.
type Options struct {
	Store               *store.Store
	Clock               clock.Clock
	Logger              *slog.Logger
	ReservedPluginNames []string
	// Jobs is the build queue.
	Jobs *jobs.Service
	// BuildsEnabled says that a build server can take jobs (the builder socket is open).
	BuildsEnabled bool
	// SubmissionsPerDay is how many versions an account may submit in 24 hours; zero takes the default.
	SubmissionsPerDay int
	// Catalog, BaseURL and Letters make the letters of a submission; without a catalog or letters none is sent.
	Catalog *i18n.Catalog
	BaseURL string
	Letters func(kind string, accountID int64, msg mail.Message)
}

// Service owns plugin registration pages and rows.
type Service struct {
	db       *store.Store
	clock    clock.Clock
	log      *slog.Logger
	builtins map[string]string
	reserved map[string]string
	site     *web.Server
	jobs     *jobs.Service
	builds   bool
	perDay   int
	catalog  *i18n.Catalog
	baseURL  string
	letters  func(kind string, accountID int64, msg mail.Message)
}

// Plugin is a registration shown to its owner.
type Plugin struct {
	ID               int64
	Name             string
	SourceURL        string
	SourceLink       string
	Folder           string
	License          string
	CreatedAt        time.Time
	ApprovedAt       *time.Time
	HoldExpiresAt    time.Time
	HoldExpiresLabel string
}

// New builds the registration service.
func New(opts Options) (*Service, error) {
	if opts.Store == nil || opts.Clock == nil || opts.Logger == nil || opts.Jobs == nil {
		return nil, errors.New("plugins: a store, clock, logger and build queue are required")
	}

	s := &Service{
		db:       opts.Store,
		clock:    opts.Clock,
		log:      opts.Logger,
		builtins: map[string]string{},
		reserved: map[string]string{},
		jobs:     opts.Jobs,
		builds:   opts.BuildsEnabled,
		perDay:   opts.SubmissionsPerDay,
		catalog:  opts.Catalog,
		baseURL:  opts.BaseURL,
		letters:  opts.Letters,
	}

	if s.perDay <= 0 {
		s.perDay = defaultSubmissionsPerDay
	}

	for _, name := range repository.BuiltinPluginNames() {
		s.builtins[foldName(name)] = name
	}

	for _, name := range opts.ReservedPluginNames {
		s.reserved[foldName(name)] = name
	}

	return s, nil
}

// cutoff is the creation time before which an unapproved row has expired.
func (s *Service) cutoff() int64 {
	return s.clock.Now().UTC().Add(-nameHoldLifetime).UnixMicro()
}

// inTx runs fn in a write transaction; the store begins every transaction as "immediate".
func (s *Service) inTx(ctx context.Context, action string, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("plugins: begin %s: %w", action, err)
	}

	defer func() { _ = tx.Rollback() }()

	if err = fn(tx); err != nil {
		return err
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("plugins: finish %s: %w", action, err)
	}

	return nil
}

// create registers a name. Every field is checked and every mistake is reported (joined), so that one attempt shows
// them all; the name's own conflicts (taken, look-alike) come from the database after that.
func (s *Service) create(ctx context.Context, accountID int64, name, sourceURL, folder, license string) (int64, error) {
	nameErr := validateName(name)

	if nameErr == nil {
		nameErr = s.validateReservedName(name)
	}

	sourceURL, sourceErr := normalizeSourceURL(sourceURL)

	if err := errors.Join(nameErr, sourceErr, validateFolder(folder), validateLicense(license)); err != nil {
		return 0, err
	}

	var id int64

	err := s.inTx(ctx, "registration", func(tx *sql.Tx) error {
		if err := requireActiveAuthor(ctx, tx, accountID); err != nil {
			return err
		}

		// The only place that removes expired rows.
		if _, err := tx.ExecContext(
			ctx,
			"DELETE FROM plugin_registrations WHERE approved_at IS NULL AND created_at <= ? AND NOT "+openSubmission,
			s.cutoff(),
		); err != nil {
			return fmt.Errorf("plugins: expire registrations: %w", err)
		}

		var count int

		if err := tx.QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM plugin_registrations WHERE account_id = ?",
			accountID,
		).Scan(&count); err != nil {
			return fmt.Errorf("plugins: count registrations: %w", err)
		}

		if count >= maxRegistrations {
			return ErrRegistrationLimit
		}

		now := s.clock.Now().UTC().UnixMicro()
		result, err := tx.ExecContext(
			ctx,
			`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			accountID,
			name,
			foldName(name),
			sourceURL,
			folder,
			license,
			now,
			now,
		)
		if isUniqueViolation(err) {
			var existingName string

			readErr := tx.QueryRowContext(
				ctx,
				"SELECT name FROM plugin_registrations WHERE name_fold = ?",
				foldName(name),
			).Scan(&existingName)

			if readErr == nil && existingName != name {
				return ErrNameLookalike
			}

			return ErrNameTaken
		}

		if err != nil {
			return fmt.Errorf("plugins: insert registration: %w", err)
		}

		if id, err = result.LastInsertId(); err != nil {
			return fmt.Errorf("plugins: read registration id: %w", err)
		}

		return nil
	})

	return id, err
}

func (s *Service) update(ctx context.Context, accountID, id int64, sourceURL, folder, license string) error {
	sourceURL, sourceErr := normalizeSourceURL(sourceURL)

	if err := errors.Join(sourceErr, validateFolder(folder), validateLicense(license)); err != nil {
		return err
	}

	return s.inTx(ctx, "update", func(tx *sql.Tx) error {
		if err := requireActiveAuthor(ctx, tx, accountID); err != nil {
			return err
		}

		result, err := tx.ExecContext(
			ctx,
			"UPDATE plugin_registrations SET source_url = ?, folder = ?, license = ?, updated_at = ? WHERE id = ? AND account_id = ? AND "+liveRows,
			sourceURL,
			folder,
			license,
			s.clock.Now().UTC().UnixMicro(),
			id,
			accountID,
			s.cutoff(),
		)
		if err != nil {
			return fmt.Errorf("plugins: update registration: %w", err)
		}

		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("plugins: check update: %w", err)
		}

		if changed != 1 {
			return ErrNotFound
		}

		return nil
	})
}

func (s *Service) release(ctx context.Context, accountID, id int64) error {
	if err := s.jobs.Expire(ctx); err != nil {
		return err
	}

	var closed []ended

	err := s.inTx(ctx, "release", func(tx *sql.Tx) error {
		if err := requireActiveAuthor(ctx, tx, accountID); err != nil {
			return err
		}

		// A build that failed and that nobody has looked at yet must not keep the name.
		var err error

		if closed, err = s.settleIn(ctx, tx, id); err != nil {
			return err
		}

		var approvedAt sql.NullInt64

		err = tx.QueryRowContext(
			ctx,
			"SELECT approved_at FROM plugin_registrations WHERE id = ? AND account_id = ? AND "+liveRows,
			id,
			accountID,
			s.cutoff(),
		).Scan(&approvedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}

		if err != nil {
			return fmt.Errorf("plugins: read registration to release: %w", err)
		}

		if approvedAt.Valid {
			return ErrNameApproved
		}

		if err = requireNoOpenSubmission(ctx, tx, id); err != nil {
			return err
		}

		if _, err = tx.ExecContext(ctx, "DELETE FROM plugin_registrations WHERE id = ? AND account_id = ?", id, accountID); err != nil {
			return fmt.Errorf("plugins: delete registration: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	s.sendEnded(ctx, closed)

	return nil
}

// MarkApprovedIn makes a registration's name permanent, inside the transaction of the caller that approves the version.
// It must run before the submission is closed: a name that only an open submission holds is still live until then. An
// expired registration is not found. The approval time is never before the creation time, which the table checks,
// even when the clock went back.
func (s *Service) MarkApprovedIn(ctx context.Context, tx *sql.Tx, id int64) error {
	result, err := tx.ExecContext(
		ctx,
		"UPDATE plugin_registrations SET approved_at = COALESCE(approved_at, MAX(created_at, ?)) WHERE id = ? AND "+liveRows,
		s.clock.Now().UTC().UnixMicro(),
		id,
		s.cutoff(),
	)
	if err != nil {
		return fmt.Errorf("plugins: mark registration approved: %w", err)
	}

	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("plugins: check approval: %w", err)
	}

	if changed != 1 {
		return ErrNotFound
	}

	return nil
}

func (s *Service) list(ctx context.Context, accountID int64) ([]Plugin, error) {
	rows, err := s.db.DB().QueryContext(
		ctx,
		`SELECT id, name, source_url, folder, license, created_at, approved_at
		FROM plugin_registrations WHERE account_id = ? AND `+liveRows+` ORDER BY name, id`,
		accountID,
		s.cutoff(),
	)
	if err != nil {
		return nil, fmt.Errorf("plugins: read registrations: %w", err)
	}

	defer func() { _ = rows.Close() }()

	plugins := []Plugin{}

	for rows.Next() {
		plugin, scanErr := scanPlugin(rows)

		if scanErr != nil {
			return nil, fmt.Errorf("plugins: read registrations: %w", scanErr)
		}

		plugins = append(plugins, plugin)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("plugins: read registrations: %w", err)
	}

	return plugins, nil
}

func (s *Service) get(ctx context.Context, accountID, id int64) (Plugin, error) {
	plugin, err := scanPlugin(s.db.DB().QueryRowContext(
		ctx,
		`SELECT id, name, source_url, folder, license, created_at, approved_at
		FROM plugin_registrations WHERE id = ? AND account_id = ? AND `+liveRows,
		id,
		accountID,
		s.cutoff(),
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Plugin{}, ErrNotFound
	}

	if err != nil {
		return Plugin{}, fmt.Errorf("plugins: read registration: %w", err)
	}

	return plugin, nil
}

type rowScanner interface {
	Scan(...any) error
}

func scanPlugin(row rowScanner) (Plugin, error) {
	var plugin Plugin
	var createdAt int64
	var approvedAt sql.NullInt64

	if err := row.Scan(
		&plugin.ID,
		&plugin.Name,
		&plugin.SourceURL,
		&plugin.Folder,
		&plugin.License,
		&createdAt,
		&approvedAt,
	); err != nil {
		return Plugin{}, err
	}

	plugin.CreatedAt = time.UnixMicro(createdAt).UTC()
	plugin.HoldExpiresAt = plugin.CreatedAt.Add(nameHoldLifetime)
	plugin.HoldExpiresLabel = plugin.HoldExpiresAt.Format("2006-01-02 15:04 UTC")

	if approvedAt.Valid {
		approved := time.UnixMicro(approvedAt.Int64).UTC()
		plugin.ApprovedAt = &approved
	}

	if checked, err := normalizeSourceURL(plugin.SourceURL); err == nil && checked == plugin.SourceURL {
		plugin.SourceLink = checked
	}

	return plugin, nil
}

func requireActiveAuthor(ctx context.Context, tx *sql.Tx, accountID int64) error {
	var active bool

	if err := tx.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM accounts WHERE id = ? AND email_key IS NOT NULL AND is_blocked = 0)",
		accountID,
	).Scan(&active); err != nil {
		return fmt.Errorf("plugins: check author account: %w", err)
	}

	if !active {
		return ErrNotFound
	}

	return nil
}

func isUniqueViolation(err error) bool {
	var sqliteErr *sqlite.Error

	return errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}
