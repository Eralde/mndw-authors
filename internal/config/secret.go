package config

import (
	"fmt"
	"log/slog"
)

const redacted = "[redacted]"

// Secret holds a value that must never reach a log, an error or a page. Every way to print or encode it
// writes a fixed placeholder; the value is only available through Reveal. The value sits behind a pointer, so that a
// Secret inside a struct of another package, whose unexported field fmt cannot ask for a method, prints as an
// address and not as the value.
type Secret struct {
	value *string
}

// NewSecret wraps a value.
func NewSecret(value string) Secret {
	return Secret{value: &value}
}

// Reveal returns the value. Call it only where the secret is used, never to build a message.
func (s Secret) Reveal() string {
	if s.value == nil {
		return ""
	}

	return *s.value
}

// IsSet reports whether a value was given.
func (s Secret) IsSet() bool {
	return s.Reveal() != ""
}

func (s Secret) String() string {
	if !s.IsSet() {
		return "[unset]"
	}

	return redacted
}

// Format covers every fmt verb (%v, %+v, %#v, %s, %q, %x), so a Secret inside a printed struct is hidden too.
func (s Secret) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(s.String()))
}

// MarshalJSON keeps the value out of any JSON dump of the settings.
func (s Secret) MarshalJSON() ([]byte, error) {
	return []byte(`"` + s.String() + `"`), nil
}

// LogValue keeps the value out of structured logs.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(s.String())
}
