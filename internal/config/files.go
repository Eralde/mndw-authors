package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// decodeStrict reads one JSON object and refuses unknown keys, so a misspelled setting, a development switch
// or a secret in the wrong file is an error and not silently ignored.
func decodeStrict(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))

	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return err
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the JSON object")
	}

	return nil
}

func applySecretsFile(s *Settings, path string) error {
	data, mode, err := readFile(path)
	if err != nil {
		return fmt.Errorf("secrets file: %w", err)
	}

	if mode.Perm()&0o077 != 0 {
		return fmt.Errorf("secrets file %s: mode %04o lets other users read it; run chmod 600", path, mode.Perm())
	}

	values, err := parseSecrets(data)
	if err != nil {
		return fmt.Errorf("secrets file %s: %w", path, err)
	}

	if v, ok := values[secretMailAPIKey]; ok {
		s.MailAPIKey = NewSecret(v)
	}

	if v, ok := values[secretAdminTOTPKey]; ok {
		s.AdminTOTPKey = NewSecret(v)
	}

	if v, ok := values[secretBuilderToken]; ok {
		s.BuilderToken = NewSecret(v)
	}

	return nil
}

// parseSecrets reads KEY=VALUE lines. Blank lines and lines starting with # are skipped; the value is the rest
// of the line, trimmed. An error names the line number and, for a repeated key, the key, but never anything a
// line holds otherwise: a malformed line may be a secret that lost its key.
func parseSecrets(data []byte) (map[string]string, error) {
	values := map[string]string{}

	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)

		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, value, ok := strings.Cut(line, "=")

		if !ok {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", i+1)
		}

		key = strings.TrimSpace(key)

		if key != secretMailAPIKey && key != secretAdminTOTPKey && key != secretBuilderToken {
			return nil, fmt.Errorf("line %d: unknown key", i+1)
		}

		if _, dup := values[key]; dup {
			return nil, fmt.Errorf("line %d: %s is set twice", i+1, key)
		}

		value = strings.TrimSpace(value)

		// Quotes would stay part of the key (this is no shell) and every letter would fail with a refusal that looks
		// like a wrong key. The line is not shown: it holds the key.
		if strings.ContainsFunc(value, func(r rune) bool { return r == '"' || r == '\'' || unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return nil, fmt.Errorf("line %d: %s must not hold quotes, spaces or control characters", i+1, key)
		}

		values[key] = value
	}

	return values, nil
}

// LoadBuilderToken reads the worker token for the builder program from its own secrets file (mode 0600). That file
// holds the token and nothing else: the builder runs as another user and must not be handed the service's secrets,
// so any other key is an error.
func LoadBuilderToken(path string) (Secret, error) {
	data, mode, err := readFile(path)
	if err != nil {
		return Secret{}, fmt.Errorf("secrets file: %w", err)
	}

	if mode.Perm()&0o077 != 0 {
		return Secret{}, fmt.Errorf("secrets file %s: mode %04o lets other users read it; run chmod 600", path, mode.Perm())
	}

	values, err := parseSecrets(data)
	if err != nil {
		return Secret{}, fmt.Errorf("secrets file %s: %w", path, err)
	}

	token, ok := values[secretBuilderToken]

	if !ok || len(values) != 1 {
		return Secret{}, fmt.Errorf("secrets file %s: it must hold %s and nothing else", path, secretBuilderToken)
	}

	if len(token) < MinBuilderTokenLength {
		return Secret{}, fmt.Errorf("%s: must be at least %d characters", secretBuilderToken, MinBuilderTokenLength)
	}

	if token == DevBuilderToken {
		return Secret{}, fmt.Errorf("%s: this is the published development token; make a token of your own", secretBuilderToken)
	}

	return NewSecret(token), nil
}
