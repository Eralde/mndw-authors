package plugins

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxSourceLength = 2048
	maxFolderLength = 1024
)

var (
	ErrSourceInvalid  = errors.New("source address is invalid")
	ErrFolderInvalid  = errors.New("plugin folder is invalid")
	ErrLicenseInvalid = errors.New("plugin license is invalid")
)

// licenses is the list of the form, in the order the page shows it.
var licenses = []string{
	"MIT",
	"Apache-2.0",
	"BSD-2-Clause",
	"BSD-3-Clause",
	"GPL-2.0-only",
	"GPL-3.0-only",
	"LGPL-3.0-only",
	"MPL-2.0",
	"ISC",
	"0BSD",
	"Unlicense",
}

// normalizeSourceURL checks a source address and returns the one spelling that is stored and shown: a lowercase host
// without a trailing dot, no trailing slash and no ".git" ending. Only printable ASCII is accepted, so what a person
// sees is what the value holds (no spaces, line breaks or look-alike letters). Normalizing a normalized address gives
// the same address.
func normalizeSourceURL(value string) (string, error) {
	if len(value) == 0 || len(value) > maxSourceLength {
		return "", ErrSourceInvalid
	}

	for _, r := range value {
		if r <= ' ' || r >= unicode.MaxASCII || r == '\\' || r == '#' {
			return "", ErrSourceInvalid
		}
	}

	// url.Parse lowers the scheme.
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(u.Host, ":") {
		return "", ErrSourceInvalid
	}

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))

	if !validSourceHost(host) {
		return "", ErrSourceInvalid
	}

	// A "." or ".." segment, also as %2e, would make the link lead somewhere else than the address reads.
	if slices.ContainsFunc(strings.Split(u.Path, "/"), func(part string) bool { return part == "." || part == ".." }) {
		return "", ErrSourceInvalid
	}

	sourcePath := strings.TrimRight(u.EscapedPath(), "/")
	sourcePath = strings.TrimSuffix(sourcePath, ".git")
	sourcePath = strings.TrimRight(sourcePath, "/")

	// A second ending would come back on the next normalization and change the address again.
	if strings.HasSuffix(sourcePath, ".git") {
		return "", ErrSourceInvalid
	}

	normalized := "https://" + host + sourcePath

	if len(normalized) > maxSourceLength {
		return "", ErrSourceInvalid
	}

	return normalized, nil
}

func validSourceHost(host string) bool {
	if strings.HasSuffix(host, ".localhost") || len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}

	labels := strings.Split(host, ".")

	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}

		for _, r := range label {
			alphanumeric := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')

			if !alphanumeric && r != '-' {
				return false
			}
		}
	}

	// A top-level label starts with a letter, so every spelling of an IPv4 address (dotted, short, decimal, hex or
	// octal) ends in a label that does not.
	last := labels[len(labels)-1]

	return last[0] >= 'a' && last[0] <= 'z'
}

// validateFolder accepts a relative path inside the repository. Only printable characters are allowed, so what is
// stored is what a person sees: no direction marks, zero-width characters or no-break spaces. The folder is not
// resolved here; whoever joins it to a checkout must check that it stays inside.
func validateFolder(folder string) error {
	if len(folder) > maxFolderLength || !utf8.ValidString(folder) || strings.TrimSpace(folder) != folder ||
		strings.HasPrefix(folder, "/") || strings.Contains(folder, "\\") {
		return ErrFolderInvalid
	}

	if strings.ContainsFunc(folder, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return ErrFolderInvalid
	}

	if slices.Contains(strings.Split(folder, "/"), "..") {
		return ErrFolderInvalid
	}

	return nil
}

func validateLicense(license string) error {
	if !slices.Contains(licenses, license) {
		return ErrLicenseInvalid
	}

	return nil
}
