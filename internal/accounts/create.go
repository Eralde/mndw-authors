package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/web"
)

const (
	minPasswordLength = 10
	maxPasswordLength = 200
	maxAuthorIDLength = 64
)

// The author ID goes into the public index as author.id and never changes.
var authorIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

var (
	errDisplayNameTaken = errors.New("display name is taken")
	errAuthorIDTaken    = errors.New("author ID is taken")
	errLinkDead         = errors.New("the link cannot be used")
)

// createData is the page behind the link. Valid is false for a link that is expired, used, unknown or whose address
// already has an account: one page for all of them.
type createData struct {
	Token       string
	Email       string
	DisplayName string
	AuthorID    string
	MessageKey  string
	WaitKey     string
	Valid       bool
	Closed      bool
}

func validateAuthorID(id string) error {
	if len(id) > maxAuthorIDLength || !authorIDPattern.MatchString(id) {
		return errors.New("author ID must be 1 to 64 characters of [a-z0-9-], starting with a letter or digit")
	}

	return nil
}

func validPassword(password string) bool {
	length := utf8.RuneCountInString(password)

	return utf8.ValidString(password) && length >= minPasswordLength && length <= maxPasswordLength
}

// getCreate shows the page behind the link and changes nothing: mail scanners and link previews open every link in
// a letter. The page names the address the account is for, so that a person who got a link they did not ask for sees
// whose address it is.
func (s *Service) getCreate(w http.ResponseWriter, r *http.Request) {
	if !s.signupOpen {
		s.render(w, r, http.StatusOK, "create", "create.title", createData{Closed: true})

		return
	}

	token := r.PathValue("token")

	email, live, err := s.linkAddress(r.Context(), token)
	if err != nil {
		s.log.Error("look up a sign-up link", "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	s.render(w, r, http.StatusOK, "create", "create.title", createData{Token: token, Email: email, Valid: live})
}

// postCreate creates the account. The link is checked before the password is hashed, and again inside the
// transaction that creates the account and deletes the links of the address.
func (s *Service) postCreate(w http.ResponseWriter, r *http.Request) {
	if !s.signupOpen {
		s.render(w, r, http.StatusForbidden, "create", "create.title", createData{Closed: true})

		return
	}

	if !web.ParseForm(w, r) {
		return
	}

	token := r.PathValue("token")

	email, live, err := s.linkAddress(r.Context(), token)
	if err != nil {
		s.log.Error("look up a sign-up link", "err", err)
		web.Error(w, r, http.StatusInternalServerError)

		return
	}

	if !live {
		s.render(w, r, http.StatusOK, "create", "create.title", createData{})

		return
	}

	// What was typed goes back into the form after an error, except the password.
	form := createData{
		Token:       token,
		Email:       email,
		DisplayName: r.PostForm.Get("display_name"),
		AuthorID:    strings.TrimSpace(r.PostForm.Get("author_id")),
		Valid:       true,
	}
	password := r.PostForm.Get("password")

	name, err := cleanDisplayName(form.DisplayName)
	if err != nil {
		s.createFailed(w, r, http.StatusBadRequest, form, "create.invalid_name")

		return
	}

	form.DisplayName = name

	if validateAuthorID(form.AuthorID) != nil {
		s.createFailed(w, r, http.StatusBadRequest, form, "create.invalid_id")

		return
	}

	if !validPassword(password) {
		s.createFailed(w, r, http.StatusBadRequest, form, "create.invalid_password")

		return
	}

	// Counted once the input is fine and a hash is next: a dead link and a bad form cost no hash and no count.
	counted, stopped, err := s.count(r.Context(), actionCreate, "", web.ClientIP(r))
	if err != nil {
		s.log.Error("count an account creation", "err", err)
		s.createFailed(w, r, http.StatusInternalServerError, form, "create.unavailable")

		return
	}

	if stopped != nil {
		form.WaitKey = waitKey(stopped.wait)

		stopped.retryAfter(w)
		s.createFailed(w, r, http.StatusTooManyRequests, form, stopped.message)

		return
	}

	passwordHash, err := s.passwords.hash(r.Context(), password)
	if errors.Is(err, errHashBusy) {
		s.giveBack(r.Context(), counted, false)
		w.Header().Set("Retry-After", "5")
		s.createFailed(w, r, http.StatusServiceUnavailable, form, "create.busy")

		return
	}

	if err != nil {
		s.log.Error("hash a password", "err", err)
		s.giveBack(r.Context(), counted, false)
		s.createFailed(w, r, http.StatusInternalServerError, form, "create.unavailable")

		return
	}

	accountID, err := s.createAccount(r.Context(), token, form, passwordHash)

	switch {
	case errors.Is(err, errLinkDead):
		s.render(w, r, http.StatusOK, "create", "create.title", createData{})

		return
	case errors.Is(err, errDisplayNameTaken):
		s.createFailed(w, r, http.StatusConflict, form, "create.name_taken")

		return
	case errors.Is(err, errAuthorIDTaken):
		s.createFailed(w, r, http.StatusConflict, form, "create.id_taken")

		return
	case err != nil:
		s.log.Error("create an account", "err", err)
		s.createFailed(w, r, http.StatusInternalServerError, form, "create.unavailable")

		return
	}

	s.signIn(w, r, accountID, "/account", "", false, false)
}

func (s *Service) createFailed(w http.ResponseWriter, r *http.Request, status int, form createData, key string) {
	form.MessageKey = key

	s.render(w, r, status, "create", "create.title", form)
}

// linkAddress returns the address of a link that can still be used: it is known, it has not expired, and no
// account uses its address.
func (s *Service) linkAddress(ctx context.Context, token string) (string, bool, error) {
	var email string

	err := s.db.DB().QueryRowContext(
		ctx,
		`SELECT email FROM signup_links
		WHERE token_hash = ? AND expires_at > ?
			AND NOT EXISTS (SELECT 1 FROM accounts WHERE accounts.email_key = signup_links.email_key)`,
		hashToken(token),
		toStored(s.clock.Now()),
	).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("look up the link: %w", err)
	}

	return email, true, nil
}

// createAccount checks the link again, creates the account and deletes every link of its address, all or nothing.
// A taken name or ID leaves the link as it was.
func (s *Service) createAccount(ctx context.Context, token string, form createData, passwordHash string) (int64, error) {
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin account creation: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	now := toStored(s.clock.Now())

	var email, emailKey string

	err = tx.QueryRowContext(
		ctx,
		"SELECT email, email_key FROM signup_links WHERE token_hash = ? AND expires_at > ?",
		hashToken(token),
		now,
	).Scan(&email, &emailKey)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errLinkDead
	}

	if err != nil {
		return 0, fmt.Errorf("look up the link: %w", err)
	}

	used, err := exists(ctx, tx, "SELECT 1 FROM accounts WHERE email_key = ?", emailKey)
	if err != nil {
		return 0, fmt.Errorf("look up the address: %w", err)
	}

	if used {
		return 0, errLinkDead
	}

	nameKey := foldDisplayName(form.DisplayName)

	taken, err := exists(ctx, tx, "SELECT 1 FROM accounts WHERE display_name_key = ?", nameKey)
	if err != nil {
		return 0, fmt.Errorf("look up the display name: %w", err)
	}

	if taken {
		return 0, errDisplayNameTaken
	}

	taken, err = exists(ctx, tx, "SELECT 1 FROM accounts WHERE author_id = ?", form.AuthorID)
	if err != nil {
		return 0, fmt.Errorf("look up the author ID: %w", err)
	}

	if taken {
		return 0, errAuthorIDTaken
	}

	result, err := tx.ExecContext(
		ctx,
		`INSERT INTO accounts (email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		email,
		emailKey,
		form.DisplayName,
		nameKey,
		form.AuthorID,
		passwordHash,
		now,
	)
	if err != nil {
		return 0, fmt.Errorf("store the account: %w", err)
	}

	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read the account id: %w", err)
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM signup_links WHERE email_key = ?", emailKey); err != nil {
		return 0, fmt.Errorf("remove the links of the address: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return 0, fmt.Errorf("finish account creation: %w", err)
	}

	return id, nil
}
