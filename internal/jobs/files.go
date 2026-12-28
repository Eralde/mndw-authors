package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// cleanLog makes a piece of a log safe to keep and to show: invalid UTF-8, control characters (also the escape of a
// terminal code), direction marks and invisible characters are replaced, so that the text reads the same in a page,
// a terminal and an editor. New lines and tabs stay; a carriage return does not, because it can overwrite a line.
func cleanLog(text string) string {
	var out strings.Builder

	out.Grow(len(text))

	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)

		switch {
		case r == utf8.RuneError && size <= 1:
			out.WriteRune('\uFFFD')
		case r == '\n' || r == '\t':
			out.WriteRune(r)
		case r < 0x20:
			out.WriteRune(0x2400 + r)
		case r == 0x7f:
			out.WriteRune('\u2421')
		case !unicode.IsPrint(r) && r != ' ':
			out.WriteRune('\uFFFD')
		default:
			out.WriteRune(r)
		}

		text = text[size:]
	}

	return out.String()
}

// logCutMarker is the first line of a log whose start was dropped to stay within the cap.
const logCutMarker = "[the start of the log is missing: it was longer than the limit]\n"

// appendLog adds a cleaned piece to the job's log and returns the new size and whether the start was dropped. A log
// that outgrows the cap keeps its end, which is where a failed build says why, behind a first line that says the start
// is missing. The file is first cut back to the size the database knows, so a write whose transaction did not commit
// cannot leave bytes behind that the next piece lands after; a log that is rewritten is replaced as a whole.
func (s *Service) appendLog(job Job, piece string) (int64, bool, error) {
	truncated := job.LogTruncated

	if piece == "" {
		return job.LogSize, truncated, nil
	}

	text := cleanLog(piece)
	dir := filepath.Join(s.dir, strconv.FormatInt(job.ID, 10))

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, false, fmt.Errorf("jobs: create the job folder: %w", err)
	}

	path := filepath.Join(dir, logFile)

	if int64(len(text)) > s.limits.LogBytes-job.LogSize {
		kept, err := s.keepEnd(path, job, text)
		if err != nil {
			return 0, false, err
		}

		return kept, true, nil
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return 0, false, fmt.Errorf("jobs: open the log: %w", err)
	}

	if err = f.Truncate(job.LogSize); err == nil {
		_, err = f.WriteAt([]byte(text), job.LogSize)
	}

	if err != nil {
		_ = f.Close()

		return 0, false, fmt.Errorf("jobs: write the log: %w", err)
	}

	if err = f.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return 0, false, fmt.Errorf("jobs: write the log: %w", err)
	}

	return job.LogSize + int64(len(text)), truncated, nil
}

// keepEnd replaces the log by its marker and the last bytes of the old log and the new piece, as many as the cap
// allows, and returns the new size.
func (s *Service) keepEnd(path string, job Job, text string) (int64, error) {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("jobs: read the log: %w", err)
	}

	// Only what the database knows of the file counts; a marker already there is written again.
	old = old[:min(int64(len(old)), job.LogSize)]

	all := strings.TrimPrefix(string(old), logCutMarker) + text
	room := int(max(s.limits.LogBytes-int64(len(logCutMarker)), 0))

	if len(all) > room {
		start := len(all) - room

		for start < len(all) && !utf8.RuneStart(all[start]) {
			start++
		}

		all = all[start:]
	}

	kept := logCutMarker + all
	temp := path + ".new"

	if err = os.WriteFile(temp, []byte(kept), 0o600); err != nil {
		return 0, fmt.Errorf("jobs: write the log: %w", err)
	}

	if err = os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)

		return 0, fmt.Errorf("jobs: replace the log: %w", err)
	}

	return int64(len(kept)), nil
}

// CleanText is the cleaning of a log, for the builder and for the difference files: what comes out is safe to show in a
// page, a terminal and an editor.
func CleanText(text string) string {
	return cleanLog(text)
}
