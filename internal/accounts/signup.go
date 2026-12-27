package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	stdmail "net/mail"
	"net/netip"
	"strings"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/web"
)

var errNotAnAddress = errors.New("not an e-mail address")

type signupData struct {
	Email      string
	MessageKey string
	// WaitKey is the text of how long to wait, for a refusal that names a time.
	WaitKey string
	Closed  bool
	Done    bool
}

// maxAddressLength is the longest address of the mail standards (RFC 5321).
const maxAddressLength = 254

// normalizeEmail trims the address and returns it with the domain in lower case (where letters go) and the
// whole address in lower case (what addresses are compared by).
//
// The rule is narrow on purpose, because a key that is too generous cannot be tightened once accounts exist: ASCII
// only (lower-casing would turn U+212A KELVIN SIGN and U+0130 into "k" and "i", so a stranger's mailbox could
// match somebody else's address), at most 254 bytes, a bare address (no display name, comment or quoted local part),
// and a domain with a dot that is not an IP address ("a@localhost" and "a@[127.0.0.1]" cannot receive mail from a
// provider).
func normalizeEmail(raw string) (address, key string, err error) {
	trimmed := strings.TrimSpace(raw)

	if len(trimmed) > maxAddressLength || !isASCII(trimmed) {
		return "", "", errNotAnAddress
	}

	parsed, err := stdmail.ParseAddress(trimmed)
	if err != nil || parsed.Name != "" || parsed.Address != trimmed {
		return "", "", errNotAnAddress
	}

	at := strings.LastIndexByte(trimmed, '@')
	domain := strings.ToLower(trimmed[at+1:])

	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, "[") || strings.HasPrefix(domain, ".") ||
		strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", "", errNotAnAddress
	}

	if _, ipErr := netip.ParseAddr(domain); ipErr == nil {
		return "", "", errNotAnAddress
	}

	address = trimmed[:at] + "@" + domain

	return address, strings.ToLower(address), nil
}

func isASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

func (s *Service) getSignup(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "signup", "signup.title", signupData{Closed: !s.signupOpen})
}

// postSignup answers every valid address with the same page: one for a new address, one for an address that already
// has an account, and one for an address typed before. The service does the same work for all of them: it stores a
// link row and sends one letter, and it does no password hash. Only the letter differs (a link, or the words "an
// account already uses this address"), and only the owner of the mailbox reads it.
func (s *Service) postSignup(w http.ResponseWriter, r *http.Request) {
	if !s.signupOpen {
		s.render(w, r, http.StatusForbidden, "signup", "signup.title", signupData{Closed: true})

		return
	}

	if !web.ParseForm(w, r) {
		return
	}

	form := signupData{Email: strings.TrimSpace(r.PostForm.Get("email"))}

	address, key, err := normalizeEmail(form.Email)
	if err != nil {
		form.MessageKey = "signup.invalid_email"

		s.render(w, r, http.StatusBadRequest, "signup", "signup.title", form)

		return
	}

	// Counted before anything is stored or sent, in one step, so that parallel requests cannot pass together.
	counted, stopped, err := s.count(r.Context(), actionSignup, key, web.ClientIP(r))
	if err != nil {
		s.log.Error("count a sign-up", "err", err)
		s.signupUnavailable(w, r)

		return
	}

	if stopped != nil {
		form.MessageKey, form.WaitKey = stopped.message, waitKey(stopped.wait)

		stopped.retryAfter(w)
		s.render(w, r, http.StatusTooManyRequests, "signup", "signup.title", form)

		return
	}

	token, err := randomToken()
	if err != nil {
		s.log.Error("make a link token", "err", err)
		s.giveBack(r.Context(), counted, false)
		s.signupUnavailable(w, r)

		return
	}

	tokenHash := hashToken(token)

	known, err := s.storeLink(r.Context(), address, key, tokenHash)
	if err != nil {
		s.log.Error("store a sign-up link", "err", err)
		s.giveBack(r.Context(), counted, false)
		s.signupUnavailable(w, r)

		return
	}

	// The letter has a time limit of its own and does not end with the request: a visitor who hangs up after the
	// provider took the letter must not make it count as unsent and give the attempt back.
	sendCtx, cancelSend := context.WithTimeout(context.WithoutCancel(r.Context()), s.letterTimeout)

	err = s.sender.Send(sendCtx, s.signupLetter(r, address, known, token))

	cancelSend()

	if errors.Is(err, mail.ErrMaybeTaken) {
		s.log.Error("send a sign-up letter: it is not known whether it left", "err", err)

		// The provider may have taken the letter, so its link works and its count stays: taking them back would let
		// a person ask again and again while letters pile up, and would leave a dead link in the first one. The page is
		// the same for a new and for a known address.
		s.render(w, r, http.StatusServiceUnavailable, "signup", "signup.title", signupData{MessageKey: "signup.uncertain"})

		return
	}

	if err != nil {
		s.log.Error("send a sign-up letter", "err", err)

		// A letter that never left leaves nothing behind, for a known address as for a new one.
		if delErr := s.deleteLink(context.WithoutCancel(r.Context()), tokenHash); delErr != nil {
			s.log.Error("remove the link of a letter that was not sent", "err", delErr)
		}

		// No letter left, so none is counted.
		s.giveBack(r.Context(), counted, false)
		s.signupUnavailable(w, r)

		return
	}

	s.render(w, r, http.StatusAccepted, "signup", "signup.title", signupData{Done: true})
}

// signupUnavailable is the one answer to a sign-up that did not work, whatever the address was.
func (s *Service) signupUnavailable(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusServiceUnavailable, "signup", "signup.title", signupData{MessageKey: "signup.unavailable"})
}

func (s *Service) signupLetter(r *http.Request, to string, known bool, token string) mail.Message {
	tr := s.catalog.Translator(i18n.Match(r.Header.Get("Accept-Language")))
	signature := tr.T("letter.signature")

	if known {
		return mail.Message{
			To:      to,
			Subject: tr.T("letter.existing.subject"),
			Text:    tr.T("letter.existing.first") + "\n\n" + signature + "\n",
		}
	}

	return mail.Message{
		To:      to,
		Subject: tr.T("letter.link.subject"),
		Text:    tr.T("letter.link.first", s.baseURL+"/create/"+token) + "\n\n" + signature + "\n",
	}
}

// storeLink stores the link of a sign-up in one transaction and says whether an account already uses the address.
// Expired links go first. The write is the same for a new and for a known address.
func (s *Service) storeLink(ctx context.Context, email, emailKey string, tokenHash []byte) (bool, error) {
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin sign-up: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	now := s.clock.Now()

	if _, err = tx.ExecContext(ctx, "DELETE FROM signup_links WHERE expires_at <= ?", toStored(now)); err != nil {
		return false, fmt.Errorf("remove expired links: %w", err)
	}

	known, err := exists(ctx, tx, "SELECT 1 FROM accounts WHERE email_key = ?", emailKey)
	if err != nil {
		return false, fmt.Errorf("look up the address: %w", err)
	}

	_, err = tx.ExecContext(
		ctx,
		"INSERT INTO signup_links (token_hash, email, email_key, expires_at) VALUES (?, ?, ?, ?)",
		tokenHash,
		email,
		emailKey,
		toStored(now.Add(linkLifetime)),
	)
	if err != nil {
		return false, fmt.Errorf("store the link: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("finish sign-up: %w", err)
	}

	return known, nil
}

func (s *Service) deleteLink(ctx context.Context, tokenHash []byte) error {
	_, err := s.db.DB().ExecContext(ctx, "DELETE FROM signup_links WHERE token_hash = ?", tokenHash)

	return err
}

// deleteExpiredLinks removes sign-up and reset links that can no longer be used. It runs at start, at every sign-up
// and at every login (a reset request deletes the expired reset links in its own transaction).
func (s *Service) deleteExpiredLinks(ctx context.Context) error {
	now := toStored(s.clock.Now())

	for _, query := range []string{"DELETE FROM signup_links WHERE expires_at <= ?", "DELETE FROM reset_links WHERE expires_at <= ?"} {
		if _, err := s.db.DB().ExecContext(ctx, query, now); err != nil {
			return fmt.Errorf("remove expired links: %w", err)
		}
	}

	return nil
}

func exists(ctx context.Context, tx *sql.Tx, query string, arg any) (bool, error) {
	var one int

	err := tx.QueryRowContext(ctx, query, arg).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	return err == nil, err
}

// randomToken is 32 random bytes in URL-safe text: the form of a link token and of a session id.
func randomToken() (string, error) {
	raw := make([]byte, 32)

	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// hashToken is what the database keeps of a token: its SHA-256.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))

	return sum[:]
}
