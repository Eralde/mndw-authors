package plugins

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/eralde/mndw-authors/internal/store"
)

var (
	// ErrNameUnknown is returned by Free when no registration has the name, written the way a registration compares it.
	ErrNameUnknown = errors.New("no plugin has this name")

	// ErrChangedHands is returned by Free when the name belongs to another registration than the one the operator was
	// asked about: it was given up and registered again, or its account was deleted and the name taken, during the prompt.
	ErrChangedHands = errors.New("the name changed hands while you were asked; nothing was freed")

	// ErrNotConfirmed is returned by Free when the operator did not confirm.
	ErrNotConfirmed = errors.New("the name was not freed: it was not confirmed")
)

// NameLookalikeError says that the name given is not registered, but a name that a registration compares as the same
// is. Only the exact name is freed, so the operator has to write it.
type NameLookalikeError struct {
	Exact string
}

func (e *NameLookalikeError) Error() string {
	return fmt.Sprintf("no plugin has this exact name; the registered name is %q", e.Exact)
}

// Freed is what the operator is told about a name that was freed: the name and the address of the account that held it,
// so that the operator can write to the author.
type Freed struct {
	PluginID  int64
	Name      string
	AccountID int64
	Email     string
}

// queryer is what the check of a name needs: the database or a transaction.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// freeable finds the registration of a name and checks that it can be freed.
func freeable(ctx context.Context, q queryer, name string) (Freed, error) {
	var freed Freed
	var approvedAt sql.NullInt64
	var email sql.NullString

	err := q.QueryRowContext(
		ctx,
		`SELECT r.id, r.name, r.approved_at, a.id, a.email
		FROM plugin_registrations r JOIN accounts a ON a.id = r.account_id WHERE r.name_fold = ?`,
		foldName(name),
	).Scan(&freed.PluginID, &freed.Name, &approvedAt, &freed.AccountID, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return Freed{}, ErrNameUnknown
	}

	if err != nil {
		return Freed{}, fmt.Errorf("plugins: find the name to free: %w", err)
	}

	freed.Email = email.String

	if freed.Name != name {
		return Freed{}, &NameLookalikeError{Exact: freed.Name}
	}

	if approvedAt.Valid {
		return freed, ErrNameApproved
	}

	if err = requireNoOpenSubmission(ctx, q, freed.PluginID); err != nil {
		return freed, err
	}

	return freed, nil
}

// Free gives a name back at the operator's request. It works on the database alone, so it runs beside a running
// service. Only a name without an approved version and without an open submission is freed: an approved name is for
// good, and a build or a review in progress must be rejected or canceled first. The row goes the way it goes when the
// author gives the name up; its closed submissions, their build jobs and files stay, with no registration.
//
// Confirm is called with the name and the holder after the first check and before anything is removed; false leaves the
// name as it is. The check is made again in the transaction that removes the row, because the confirmation can take
// as long as the operator needs. A confirmation is for the registration it was asked about: when the name has another
// registration by then, nothing is freed (ids are never reused).
func Free(ctx context.Context, db *store.Store, name string, confirm func(Freed) bool) (Freed, error) {
	freed, err := freeable(ctx, db.DB(), name)
	if err != nil {
		return freed, err
	}

	if confirm != nil && !confirm(freed) {
		return freed, ErrNotConfirmed
	}

	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		return freed, fmt.Errorf("plugins: begin freeing a name: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	again, err := freeable(ctx, tx, name)
	if err != nil {
		return again, err
	}

	if again.PluginID != freed.PluginID {
		return freed, ErrChangedHands
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM plugin_registrations WHERE id = ?", freed.PluginID); err != nil {
		return freed, fmt.Errorf("plugins: free the name: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return freed, fmt.Errorf("plugins: finish freeing a name: %w", err)
	}

	return freed, nil
}
