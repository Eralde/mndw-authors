// Package snapshot holds the one rule set for a source snapshot: the tar of a plugin's sources that a reviewer reads
// and a build starts from. Rewrite parses a tar, checks every entry and writes a new tar of its own, so a stored
// snapshot is never the bytes of whoever made it but the output of this code from the parsed fields.
//
// What a later stage may trust about a stored snapshot:
//
//   - it is a plain tar with only regular files, directories and symbolic links: no hard links, devices, pipes,
//     sparse files or extended attributes, and no owner, time or group (uid, gid, time are zero; the mode is 0644,
//     0755 or, for a link, 0777);
//   - every name is relative, clean, valid UTF-8 and printable (no control, direction or invisible characters), has
//     no "." or ".." part, no part that reads ".git" or "node_modules" in any case, and is unique; no two names differ
//     only in case or in Unicode form; no name has a file or a link as one of its parent folders;
//   - a link target is relative, has ".." only at its start, and never leaves the tree; it may point at a name that is
//     not there;
//   - the counts and sizes are under the limits.
//
// Links stay inside the tree when the snapshot is unpacked into an empty folder and nothing else adds links there:
// every parent folder of a link is a real folder (no name has a link as a parent), and ".." comes first in a target,
// so each step of a target climbs out of real folders only and can never pass a link on the way up. Without the rule
// "only at the start", "x/d -> .." and "x/l -> d/.." would lead out. This holds for the unpacked tree and for nothing
// else: it does not promise that a link points at a file, or at one that is harmless.
//
// "node_modules" is refused as a name so that the locked packages are always the ones the installer fetches: a
// committed "node_modules" that matches what the installer expects is taken as already installed and nothing is
// fetched, so an author could replace the packages of the lockfile with their own files.
//
// What it cannot promise: the commit of a job and its snapshot are tied only by the builder's word. A builder that has
// been taken over can send a commit that is not the one of this snapshot, and a snapshot that is not the sources of
// any commit; nothing in the service can check that without fetching the repository itself. A reader of a snapshot
// (the review, the check of a result) must therefore treat "built from this commit" as a claim of the builder, and
// judge the content, which is exactly what is stored and later built.
package snapshot

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	maxNameLength   = 4096
	maxPartLength   = 255
	maxDepth        = 64
	maxTargetLength = 1024
	// perEntryAllowance bounds the bytes of headers a stream may carry per entry (long names, padding).
	perEntryAllowance = 8192
)

var (
	// ErrTooLarge means a size or a count is over its limit.
	ErrTooLarge = errors.New("snapshot is over a size limit")
	// ErrInvalid means an entry breaks a rule of the snapshot.
	ErrInvalid = errors.New("snapshot breaks a rule")
	// ErrMalformed means the bytes are not a tar, or end too early.
	ErrMalformed = errors.New("snapshot is not a complete tar")
)

// Limits caps a snapshot.
type Limits struct {
	// MaxEntries is the number of files, folders and links.
	MaxEntries int
	// MaxBytes is the sum of the sizes of all files.
	MaxBytes int64
}

// DefaultLimits are the limits of the service unless its settings say otherwise.
var DefaultLimits = Limits{MaxEntries: 10000, MaxBytes: 32 << 20}

// Summary describes a snapshot that passed.
type Summary struct {
	Files    int
	Dirs     int
	Symlinks int
	Bytes    int64

	kinds map[string]byte
}

// HasDir reports whether a clean relative folder is in the snapshot ("" is the root). A folder that is a file or a
// link is not one.
func (s *Summary) HasDir(folder string) bool {
	return folder == "" || s.kinds[folder] == 'd'
}

// Rewrite reads a tar from src, checks it and writes the canonical tar to dst. On an error dst holds a partial tar
// and must be thrown away. A nil dst only checks.
func Rewrite(dst io.Writer, src io.Reader, lim Limits) (Summary, error) {
	if dst == nil {
		dst = io.Discard
	}

	if lim.MaxEntries <= 0 || lim.MaxBytes <= 0 {
		return Summary{}, errors.New("snapshot: limits must be positive")
	}

	inputCap := lim.MaxBytes + int64(lim.MaxEntries)*perEntryAllowance + 1<<20
	limited := &capReader{r: src, left: inputCap}
	reader := tar.NewReader(limited)
	writer := tar.NewWriter(dst)
	state := newState()
	sum := Summary{}

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			if limited.exceeded {
				return Summary{}, fmt.Errorf("%w: input", ErrTooLarge)
			}

			return Summary{}, fmt.Errorf("%w: %w", ErrMalformed, err)
		}

		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		if sum.Files+sum.Dirs+sum.Symlinks >= lim.MaxEntries {
			return Summary{}, fmt.Errorf("%w: entries", ErrTooLarge)
		}

		canon, err := state.accept(header)
		if err != nil {
			return Summary{}, err
		}

		if canon.Typeflag == tar.TypeReg {
			if header.Size < 0 || header.Size > lim.MaxBytes-sum.Bytes {
				return Summary{}, fmt.Errorf("%w: bytes", ErrTooLarge)
			}

			sum.Bytes += header.Size
			sum.Files++
		}

		sum.Dirs += btoi(canon.Typeflag == tar.TypeDir)
		sum.Symlinks += btoi(canon.Typeflag == tar.TypeSymlink)

		if err = writer.WriteHeader(canon); err != nil {
			return Summary{}, fmt.Errorf("write the snapshot: %w", err)
		}

		if canon.Typeflag != tar.TypeReg {
			continue
		}

		if _, err = io.CopyN(writer, reader, canon.Size); err != nil {
			if limited.exceeded {
				return Summary{}, fmt.Errorf("%w: input", ErrTooLarge)
			}

			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return Summary{}, fmt.Errorf("%w: file ends early", ErrMalformed)
			}

			return Summary{}, fmt.Errorf("copy a file: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return Summary{}, fmt.Errorf("finish the snapshot: %w", err)
	}

	sum.kinds = state.kinds

	return sum, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}

	return 0
}

// capReader fails after its allowance, so a stream of nothing but headers or zero blocks cannot run on.
type capReader struct {
	r        io.Reader
	left     int64
	exceeded bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		c.exceeded = true

		return 0, errors.New("input limit")
	}

	if int64(len(p)) > c.left {
		p = p[:c.left]
	}

	n, err := c.r.Read(p)
	c.left -= int64(n)

	return n, err
}

type state struct {
	// kinds maps an exact path to 'd', 'f' or 'l', parents included.
	kinds map[string]byte
	// folded maps the case- and form-folded path to the exact one.
	folded map[string]string
}

func newState() *state {
	return &state{kinds: map[string]byte{}, folded: map[string]string{}}
}

// accept checks one header and returns the canonical one.
func (s *state) accept(h *tar.Header) (*tar.Header, error) {
	var kind byte

	canon := &tar.Header{ModTime: time.Unix(0, 0)}

	switch h.Typeflag {
	case tar.TypeReg:
		kind = 'f'
		canon.Typeflag = tar.TypeReg
		canon.Mode = 0o644

		if h.Mode&0o111 != 0 {
			canon.Mode = 0o755
		}

		canon.Size = h.Size
	case tar.TypeDir:
		kind = 'd'
		canon.Typeflag = tar.TypeDir
		canon.Mode = 0o755
	case tar.TypeSymlink:
		kind = 'l'
		canon.Typeflag = tar.TypeSymlink
		canon.Mode = 0o777
	default:
		return nil, fmt.Errorf("%w: entry type", ErrInvalid)
	}

	name := h.Name

	if kind == 'd' {
		name = strings.TrimSuffix(name, "/")
	}

	if err := checkName(name); err != nil {
		return nil, err
	}

	if kind == 'l' {
		if err := checkTarget(name, h.Linkname); err != nil {
			return nil, err
		}

		canon.Linkname = h.Linkname
	} else if h.Linkname != "" {
		return nil, fmt.Errorf("%w: link target on a non-link", ErrInvalid)
	}

	if err := s.add(name, kind); err != nil {
		return nil, err
	}

	canon.Name = name

	if kind == 'd' {
		canon.Name = name + "/"
	}

	return canon, nil
}

// add records a name and refuses what cannot exist next to the names before it.
func (s *state) add(name string, kind byte) error {
	parts := strings.Split(name, "/")

	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		last := i == len(parts)-1
		key := fold(prefix)

		if exact, seen := s.folded[key]; seen && exact != prefix {
			return fmt.Errorf("%w: names that differ only in case", ErrInvalid)
		}

		have, exists := s.kinds[prefix]

		switch {
		case !last && exists && have != 'd':
			return fmt.Errorf("%w: a file or a link is used as a folder", ErrInvalid)
		case last && exists && (have != 'd' || kind != 'd'):
			return fmt.Errorf("%w: a name is used twice", ErrInvalid)
		}

		s.folded[key] = prefix

		if !exists {
			if last {
				s.kinds[prefix] = kind
			} else {
				s.kinds[prefix] = 'd'
			}
		}
	}

	return nil
}

func fold(name string) string {
	return strings.ToLower(norm.NFC.String(name))
}

func checkName(name string) error {
	if name == "" || len(name) > maxNameLength || !utf8.ValidString(name) || strings.HasPrefix(name, "/") {
		return fmt.Errorf("%w: name", ErrInvalid)
	}

	parts := strings.Split(name, "/")

	if len(parts) > maxDepth {
		return fmt.Errorf("%w: depth", ErrInvalid)
	}

	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > maxPartLength || isGit(part) ||
			strings.EqualFold(part, "node_modules") || strings.ContainsFunc(part, func(r rune) bool { return !unicode.IsPrint(r) || r == '\\' }) {
			return fmt.Errorf("%w: name", ErrInvalid)
		}
	}

	return nil
}

// isGit reports a part that git or a file system would read as the repository's own folder: ".git" in any case,
// also with the trailing dots and spaces that Windows ignores.
func isGit(part string) bool {
	return strings.EqualFold(strings.TrimRight(part, ". "), ".git")
}

// checkTarget requires a relative target with ".." only at its start that stays inside the tree.
func checkTarget(name, target string) error {
	if target == "" || len(target) > maxTargetLength || !utf8.ValidString(target) || strings.HasPrefix(target, "/") ||
		strings.HasSuffix(target, "/") {
		return fmt.Errorf("%w: link target", ErrInvalid)
	}

	depth := len(strings.Split(path.Dir(name), "/"))

	if path.Dir(name) == "." {
		depth = 0
	}

	climbing := true
	ups := 0

	for _, part := range strings.Split(target, "/") {
		switch {
		case part == "" || part == "." || len(part) > maxPartLength || isGit(part):
			return fmt.Errorf("%w: link target", ErrInvalid)
		case part == "..":
			if !climbing {
				return fmt.Errorf("%w: link target", ErrInvalid)
			}

			ups++
		default:
			climbing = false

			if strings.ContainsFunc(part, func(r rune) bool { return !unicode.IsPrint(r) || r == '\\' }) {
				return fmt.Errorf("%w: link target", ErrInvalid)
			}
		}
	}

	if ups > depth {
		return fmt.Errorf("%w: link leaves the tree", ErrInvalid)
	}

	return nil
}
