// Package mail sends letters. A Sender is the seam: the provider's client (not written yet) and the development
// outbox, which writes each letter as an .eml file, both implement it.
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

// Sender delivers a letter.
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
