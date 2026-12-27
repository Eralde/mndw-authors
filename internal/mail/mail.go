// Package mail sends letters. A Sender is the seam: a mail provider's client and the development outbox, which
// writes each letter as an .eml file, both implement it.
package mail

import (
	"context"
	"errors"
	"strings"
)

// ErrInvalidHeader is returned for an address or subject that holds a line break: it could add headers.
var ErrInvalidHeader = errors.New("a header value holds a line break")

// Message is one plain-text letter to one address.
type Message struct {
	To      string
	Subject string
	Text    string
}

// ErrMaybeTaken marks an error of Send after which the letter may still arrive: the request left and the answer is
// missing, cut, broken or a server failure. A caller must not treat such a letter as unsent (no taking back a link or a
// count), because that lets a person ask again and again while letters pile up.
var ErrMaybeTaken = errors.New("the letter may have been accepted")

// Sender delivers a letter. The error of Send is logged, so it must never contain the recipient's address (providers
// often repeat it in their answers: a client wraps or replaces such text). Send must return when ctx ends: the service
// waits for the letters that go out after an answer, and a sender that ignores its context holds up the shutdown.
// Send wraps ErrMaybeTaken in every error after which the letter may have left; an error without it (a local check,
// no connection, a refusal in the 4xx range) means that surely no letter left.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

func checkHeaders(m Message) error {
	if strings.ContainsAny(m.To, "\r\n") || strings.ContainsAny(m.Subject, "\r\n") {
		return ErrInvalidHeader
	}

	if strings.TrimSpace(m.To) == "" {
		return errors.New("a letter needs an address")
	}

	return nil
}
