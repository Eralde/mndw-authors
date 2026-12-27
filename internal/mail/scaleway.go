package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	stdmail "net/mail"
	"net/url"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/config"
)

const (
	// scalewayHost and scalewayPath name the provider's Transactional Email API. The region is fixed: the service
	// sends from one domain that lives in one region.
	scalewayHost = "https://api.scaleway.com"
	scalewayPath = "/transactional-email/v1alpha1/regions/fr-par/emails"

	// MinSubjectLength is the shortest subject, in characters, that the provider accepts.
	MinSubjectLength = 10

	// DefaultScalewayTimeout is the one time limit of a Send, retry included. A sign-up sends its letter inside the
	// request and the person waits (the server cuts an answer after 60 s, the account service cuts a letter after
	// 30 s), so the client gives up before both and the page that tells the person about the failure still gets out.
	DefaultScalewayTimeout = 20 * time.Second

	// maxAnswerBytes is as much of an answer as the client reads: one e-mail is about a kilobyte, an error less.
	maxAnswerBytes = 64 << 10

	retryDelay = 500 * time.Millisecond
	dialLimit  = 5 * time.Second
)

// errorType is the shape of the "type" a provider error carries. Anything else is dropped from the message: the type
// comes from the other side and must not carry text of a letter.
var errorType = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)

// ProviderError is an HTTP answer that is not a success. It holds the status and the provider's error type only.
type ProviderError struct {
	Status int
	Type   string
}

func (e *ProviderError) Error() string {
	what := "the mail provider answered with an error"

	switch {
	case e.Type == "quotas_exceeded" || e.Status == http.StatusTooManyRequests:
		what = "the mail provider's quota is used up"
	case e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden ||
		e.Type == "denied_authentication" || e.Type == "permissions_denied":
		what = "the mail provider refused the key, its rights or the project id"
	case e.Status == http.StatusBadRequest:
		what = "the mail provider refused the message"
	}

	text := fmt.Sprintf("%s (HTTP %d)", what, e.Status)

	if e.Type != "" {
		text = fmt.Sprintf("%s (HTTP %d, %s)", what, e.Status, e.Type)
	}

	if errors.Is(e.Unwrap(), ErrMaybeTaken) {
		text += ": " + ErrMaybeTaken.Error()
	}

	return text
}

// Unwrap says that a letter may have been taken after any answer that is not a refusal of the 4xx range: a server
// failure or a redirect comes after the provider has read the request.
func (e *ProviderError) Unwrap() error {
	if e.Status >= 400 && e.Status < 500 {
		return nil
	}

	return ErrMaybeTaken
}

// ScalewayOptions is what the client needs.
type ScalewayOptions struct {
	// From is the sender, "Name <a@b>" or "a@b". Its domain must be verified at the provider.
	From string
	// ProjectID is the provider's project the letters belong to.
	ProjectID string
	// APIKey is the secret key of an API key that may send mail in that project.
	APIKey config.Secret
	// Logger gets one line per accepted letter, with the provider's id of it. Nil logs nothing.
	Logger *slog.Logger
}

// Scaleway sends letters through Scaleway's Transactional Email API, plain text only.
type Scaleway struct {
	from      stdmail.Address
	projectID string
	key       config.Secret
	log       *slog.Logger
	client    *http.Client
	base      string
	timeout   time.Duration
	retryWait time.Duration
}

// NewScaleway checks the options and returns the sender.
func NewScaleway(opts ScalewayOptions) (*Scaleway, error) {
	from, err := stdmail.ParseAddress(opts.From)
	if err != nil {
		return nil, errors.New("the sender address is not an address")
	}

	if opts.ProjectID == "" || !opts.APIKey.IsSet() {
		return nil, errors.New("the mail provider needs a project id and a key")
	}

	logger := opts.Logger

	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &Scaleway{
		from:      *from,
		projectID: opts.ProjectID,
		key:       opts.APIKey,
		log:       logger,
		client: &http.Client{
			// No proxy from the environment, and no kept-open connection: a connection that stays warm after a letter
			// would make the next sign-up faster only when a reset letter went out before it, which tells a stranger
			// whether an address has an account; and a connection that a firewall forgot makes the next letter wait for
			// the whole time limit.
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: dialLimit}).DialContext,
				TLSHandshakeTimeout: dialLimit,
				DisableKeepAlives:   true,
			},
			// A redirect is an answer to report, not a place to send the key and the letter to.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		base:      scalewayHost,
		timeout:   DefaultScalewayTimeout,
		retryWait: retryDelay,
	}, nil
}

type scalewayAddress struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

type scalewayRequest struct {
	From      scalewayAddress   `json:"from"`
	To        []scalewayAddress `json:"to"`
	Subject   string            `json:"subject"`
	Text      string            `json:"text"`
	ProjectID string            `json:"project_id"`
}

// Send hands the letter to the provider and returns once the provider has taken it: the provider delivers later, so
// success means "on its way" and nothing more. The whole call, retry included, ends at the time limit. The one retry
// happens only when no connection could be made, which proves that nothing was sent; after a timeout or any answer
// the letter may be accepted, so it is never repeated.
func (s *Scaleway) Send(ctx context.Context, m Message) error {
	if err := checkHeaders(m); err != nil {
		return err
	}

	if utf8.RuneCountInString(m.Subject) < MinSubjectLength {
		return fmt.Errorf("the subject has fewer than %d characters, which the mail provider refuses", MinSubjectLength)
	}

	body, err := json.Marshal(scalewayRequest{
		From:      scalewayAddress{Name: s.from.Name, Email: s.from.Address},
		To:        []scalewayAddress{{Email: m.To}},
		Subject:   m.Subject,
		Text:      m.Text,
		ProjectID: s.projectID,
	})
	if err != nil {
		return errors.New("encode the letter")
	}

	ctx, cancel := context.WithTimeout(ctx, s.timeout)

	defer cancel()

	id, noConnection, err := s.post(ctx, body)

	if err != nil && noConnection && ctx.Err() == nil {
		// When the limit ends while waiting, the error of the failed dial stays: no letter left.
		select {
		case <-time.After(s.retryWait):
			id, _, err = s.post(ctx, body)
		case <-ctx.Done():
		}
	}

	if err != nil {
		return err
	}

	s.log.Info("the mail provider took a letter", "id", id)

	return nil
}

// post makes one request. noConnection says that the connection could not be made, so no byte of the letter left.
func (s *Scaleway) post(ctx context.Context, body []byte) (id string, noConnection bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+scalewayPath, bytes.NewReader(body))
	if err != nil {
		return "", false, errors.New("build the request")
	}

	req.Header.Set("X-Auth-Token", s.key.Reveal())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "mndw-authors")

	resp, err := s.client.Do(req)
	if err != nil {
		var op *net.OpError

		return "", errors.As(err, &op) && op.Op == "dial", transportError(ctx, err)
	}

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return "", false, transportError(ctx, err)
	}

	// An answer cut at the limit is not valid JSON, so it fails the checks below like any other broken answer.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", false, providerError(resp.StatusCode, answer)
	}

	var parsed struct {
		Emails []struct {
			ID string `json:"id"`
		} `json:"emails"`
	}

	if json.Unmarshal(answer, &parsed) != nil {
		return "", false, fmt.Errorf("the mail provider's answer is not JSON: %w", ErrMaybeTaken)
	}

	if len(parsed.Emails) != 1 || parsed.Emails[0].ID == "" {
		return "", false, fmt.Errorf("the mail provider's answer does not hold one e-mail: %w", ErrMaybeTaken)
	}

	return parsed.Emails[0].ID, false, nil
}

// providerError keeps the status and the error type of a failed answer; the provider's message repeats the address,
// so it is never kept.
func providerError(status int, answer []byte) error {
	e := &ProviderError{Status: status}

	var parsed struct {
		Type string `json:"type"`
	}

	if json.Unmarshal(answer, &parsed) == nil && errorType.MatchString(parsed.Type) {
		e.Type = parsed.Type
	}

	return e
}

// transportError names what went wrong. The text of Go's own error is kept only for a failed dial, which holds the
// address of the provider and nothing from the other side; every other transport error can quote what the other side
// sent (a broken status line, a redirect address that repeats the recipient), so a fixed text replaces it.
func transportError(ctx context.Context, err error) error {
	var op *net.OpError

	if errors.As(err, &op) && op.Op == "dial" {
		if ctx.Err() != nil {
			return fmt.Errorf("no connection to the mail provider before the time limit: %w", ctx.Err())
		}

		var urlErr *url.Error

		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return fmt.Errorf("connect to the mail provider: %w", err)
	}

	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("the mail provider did not answer in time: %w: %w", context.DeadlineExceeded, ErrMaybeTaken)
		}

		return fmt.Errorf("sending was canceled: %w: %w", context.Canceled, ErrMaybeTaken)
	}

	var certErr *tls.CertificateVerificationError

	// The handshake fails before the request is sent: the key and the letter went nowhere.
	if errors.As(err, &certErr) {
		return errors.New("the mail provider's certificate was not accepted")
	}

	return fmt.Errorf("the connection to the mail provider broke or its answer was not understood: %w", ErrMaybeTaken)
}
