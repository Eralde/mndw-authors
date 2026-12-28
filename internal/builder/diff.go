package builder

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/jobs"
)

// maxDiffLine is the longest line a difference keeps: a minified bundle is one line of megabytes, which no reader
// and no page can use. A line that is cut counts as a cut difference.
const maxDiffLine = 8 << 10

// Diff is the difference between the previous snapshot and the new one. A cut is visible: a difference that was cut
// at its cap, or that lost a long line, is marked and is never the same as no change.
type Diff struct {
	Patch          []byte
	Locks          []byte
	PatchTruncated bool
	LocksTruncated bool
}

func (r *jobRun) diff(ctx context.Context) error {
	if r.spec.Previous == nil {
		return nil
	}

	if err := r.rep.Stage(ctx, jobs.StageDiffing); err != nil {
		return err
	}

	previous := filepath.Join(r.dir, "previous.tar")

	if err := r.download(ctx, previous); err != nil {
		return err
	}

	limits := r.spec.Limits
	maxOut := limits.PatchBytes + limits.LockBytes + 64<<10
	out := &limitedBuffer{max: int(maxOut)}

	st := stage{
		name:   "diff",
		script: "diff.sh",
		args:   []string{fmt.Sprint(limits.PatchBytes), fmt.Sprint(limits.LockBytes)},
		limits: r.b.opts.Limits.Diff,
		mounts: []Mount{
			{Source: previous, Target: "/mndw/in/old.tar"},
			{Source: r.out.SnapshotPath, Target: "/mndw/in/new.tar"},
		},
		stdout: out,
		maxOut: maxOut,
	}

	code, _, err := r.execute(ctx, st)
	if err != nil {
		return runError(err)
	}

	if code != 0 {
		return fail(jobs.CodeBuilderError)
	}

	diff, err := parseDiff(out.Bytes(), limits)
	if err != nil {
		return fail(jobs.CodeBuilderError)
	}

	r.out.Diff = diff

	return nil
}

// download fetches the previous snapshot and checks it against the size and the digest the service named.
func (r *jobRun) download(ctx context.Context, path string) error {
	file, err := createInput(path)
	if err != nil {
		return fmt.Errorf("builder: create the previous snapshot file: %w", err)
	}

	digest := sha256.New()
	counter := &countWriter{}

	size, sum, err := r.rep.Previous(ctx, io.MultiWriter(file, digest, counter))

	if closeErr := file.Close(); err == nil {
		err = closeErr
	}

	if err != nil {
		return err
	}

	want := r.spec.Previous

	if counter.n != want.Size || size != want.Size || sum != want.SHA256 || hex.EncodeToString(digest.Sum(nil)) != want.SHA256 {
		return errors.New("builder: the previous snapshot is not the one the service named")
	}

	return nil
}

// parseDiff reads the stage's tar: exactly the two difference files, and the two empty markers a cut leaves. Nothing
// else is read, and no member's name is used as a path.
func parseDiff(data []byte, limits jobs.Limits) (*Diff, error) {
	reader := tar.NewReader(bytes.NewReader(data))
	files := map[string][]byte{}

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("read the difference: %w", err)
		}

		name := strings.TrimPrefix(header.Name, "./")

		var limit int64

		switch name {
		case "patch.diff":
			limit = limits.PatchBytes
		case "lockfiles.diff":
			limit = limits.LockBytes
		case "patch.truncated", "lockfiles.truncated":
			limit = 0
		default:
			return nil, errors.New("an unexpected file in the difference")
		}

		if header.Typeflag != tar.TypeReg || header.Size > limit || files[name] != nil {
			return nil, errors.New("a bad file in the difference")
		}

		content, err := io.ReadAll(io.LimitReader(reader, limit+1))
		if err != nil || int64(len(content)) > limit {
			return nil, errors.New("a bad file in the difference")
		}

		files[name] = append([]byte{}, content...)
	}

	patch, hasPatch := files["patch.diff"]
	locks, hasLocks := files["lockfiles.diff"]

	if !hasPatch || !hasLocks {
		return nil, errors.New("the difference is incomplete")
	}

	diff := &Diff{}

	diff.Patch, diff.PatchTruncated = tidy(patch, limits.PatchBytes, files["patch.truncated"] != nil)
	diff.Locks, diff.LocksTruncated = tidy(locks, limits.LockBytes, files["lockfiles.truncated"] != nil)

	return diff, nil
}

// tidy cleans a difference for people (no terminal code, no carriage return, no invisible character, no bad UTF-8),
// cuts a line that is too long, and keeps it within its cap. It says whether anything was lost.
func tidy(data []byte, limit int64, cut bool) ([]byte, bool) {
	var out strings.Builder

	for _, line := range strings.SplitAfter(jobs.CleanText(string(data)), "\n") {
		if len(line) > maxDiffLine {
			cutAt := maxDiffLine

			for cutAt > 0 && !utf8.RuneStart(line[cutAt]) {
				cutAt--
			}

			line = line[:cutAt] + " [line cut]\n"
			cut = true
		}

		out.WriteString(line)
	}

	text := out.String()

	if int64(len(text)) > limit {
		cutAt := int(limit)

		for cutAt > 0 && !utf8.RuneStart(text[cutAt]) {
			cutAt--
		}

		text = text[:cutAt]
		cut = true
	}

	return []byte(text), cut
}
