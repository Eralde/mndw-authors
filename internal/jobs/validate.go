package jobs

import (
	"errors"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxSourceLength = 2048
	maxTagLength    = 128
	maxFolderLength = 1024
)

var (
	ErrSourceInvalid = errors.New("source address is not allowed for a build")
	ErrTagInvalid    = errors.New("tag is not allowed for a build")
	ErrFolderInvalid = errors.New("plugin folder is not allowed for a build")
)

// TagProblem says why a tag was refused, in the words a page needs.
type TagProblem string

const (
	TagEmpty      TagProblem = "empty"
	TagTooLong    TagProblem = "too-long"
	TagStart      TagProblem = "start"
	TagCharacters TagProblem = "characters"
	TagShape      TagProblem = "shape"
)

// TagError is the error of ValidateTag: it is ErrTagInvalid and it carries the first reason found.
type TagError struct {
	Problem TagProblem
}

func (e *TagError) Error() string {
	return ErrTagInvalid.Error() + ": " + string(e.Problem)
}

// Is makes every TagError an ErrTagInvalid.
func (e *TagError) Is(target error) bool {
	return target == ErrTagInvalid
}

func isAlphanumeric(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// ValidateTag checks a tag name. It is stricter than git's own rule, so an author's text can neither be read as an
// option (no leading dash) nor as a pattern for `ls-remote` (no glob characters). The error is a *TagError that says
// which rule the tag broke first.
func ValidateTag(tag string) error {
	switch {
	case tag == "":
		return &TagError{TagEmpty}
	case len(tag) > maxTagLength:
		return &TagError{TagTooLong}
	case !isAlphanumeric(tag[0]):
		return &TagError{TagStart}
	}

	// The whole alphabet of a tag: no glob characters, no space, no characters git reserves in a name
	// (`~ ^ : ? * [ \`), no `@{`.
	for i := 1; i < len(tag); i++ {
		if !isAlphanumeric(tag[i]) && !strings.ContainsRune("._+/-", rune(tag[i])) {
			return &TagError{TagCharacters}
		}
	}

	if strings.Contains(tag, "..") || strings.Contains(tag, "//") || strings.HasSuffix(tag, "/") ||
		strings.HasSuffix(tag, ".") || strings.HasSuffix(tag, ".lock") || strings.Contains(tag, "/.") ||
		strings.Contains(tag, "./") {
		return &TagError{TagShape}
	}

	return nil
}

// ValidateFolder checks the plugin folder as the registration does (relative, printable, no `..`); the builder joins
// it to the sources with a check of its own.
func ValidateFolder(folder string) error {
	if len(folder) > maxFolderLength || !utf8.ValidString(folder) || strings.TrimSpace(folder) != folder ||
		strings.HasPrefix(folder, "/") || strings.Contains(folder, "\\") {
		return ErrFolderInvalid
	}

	if strings.ContainsFunc(folder, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return ErrFolderInvalid
	}

	for _, part := range strings.Split(folder, "/") {
		if part == ".." {
			return ErrFolderInvalid
		}
	}

	return nil
}

// Source is a checked source address.
type Source struct {
	// URL is the address as it is handed to git, byte for byte.
	URL string
	// Host is the lower-case name of the https host; empty for a local file source.
	Host string
	// Local is true for a file:// source of a development run.
	Local bool
}

// ParseSource checks a repository address. Only https addresses with a host name pass; a file:// address passes
// only when allowLocal is set, which only a development run sets. The address is never decoded: it is checked as
// written and handed on as written.
func ParseSource(raw string, allowLocal bool) (Source, error) {
	if len(raw) == 0 || len(raw) > maxSourceLength {
		return Source{}, ErrSourceInvalid
	}

	for _, r := range raw {
		if r <= ' ' || r >= unicode.MaxASCII || r == '\\' || r == '#' || r == '?' {
			return Source{}, ErrSourceInvalid
		}
	}

	if err := checkEscapes(raw); err != nil {
		return Source{}, err
	}

	if strings.HasPrefix(raw, "file://") {
		return parseLocal(raw, allowLocal)
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.HasPrefix(raw, "https://") || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return Source{}, ErrSourceInvalid
	}

	host := u.Host

	// The host is written in its one canonical spelling: lower case, no dot at the end, no port, no brackets. The
	// proxy compares it byte for byte with what the client asks for.
	if host != strings.ToLower(host) || strings.ContainsAny(host, ":[]@") || !validHostName(host) {
		return Source{}, ErrSourceInvalid
	}

	for _, part := range strings.Split(u.EscapedPath(), "/") {
		if part == "." || part == ".." {
			return Source{}, ErrSourceInvalid
		}
	}

	return Source{URL: raw, Host: host}, nil
}

func parseLocal(raw string, allowLocal bool) (Source, error) {
	if !allowLocal || !strings.HasPrefix(raw, "file:///") || strings.Contains(raw, "%") {
		return Source{}, ErrSourceInvalid
	}

	if p := strings.TrimPrefix(raw, "file://"); path.Clean(p) != p {
		return Source{}, ErrSourceInvalid
	}

	return Source{URL: raw, Local: true}, nil
}

// checkEscapes refuses a percent sign that is not followed by two hex digits, and an escape for a control
// character, a slash, a backslash or a dot: those would make the address read differently to a person and to the host.
func checkEscapes(raw string) error {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '%' {
			continue
		}

		if i+2 >= len(raw) || !isHex(raw[i+1]) || !isHex(raw[i+2]) {
			return ErrSourceInvalid
		}

		switch strings.ToLower(raw[i+1 : i+3]) {
		case "2f", "5c", "7f", "2e":
			return ErrSourceInvalid
		}

		if raw[i+1] == '0' || raw[i+1] == '1' {
			return ErrSourceInvalid
		}

		i += 2
	}

	return nil
}

func isHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// validHostName is a DNS name of at least two labels whose last label starts with a letter, so no spelling of an IP
// address (dotted, short, decimal, hex or octal) passes.
func validHostName(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}

	labels := strings.Split(host, ".")

	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}

		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}

	last := labels[len(labels)-1]

	return last[0] >= 'a' && last[0] <= 'z'
}

// CleanFolder returns the folder inside the sources: "" for the root, otherwise a clean relative path. It never
// returns a path with `..` or a leading slash; it only cleans, it does not look at the files.
func CleanFolder(folder string) (string, error) {
	if err := ValidateFolder(folder); err != nil {
		return "", err
	}

	cleaned := path.Clean("/" + folder)

	if cleaned == "/" {
		return "", nil
	}

	return strings.TrimPrefix(cleaned, "/"), nil
}
