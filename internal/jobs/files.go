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

// appendLog adds a cleaned piece to the job's log up to the cap and returns the new size and whether anything was
// left out. The file is first cut back to the size the database knows, so a write whose transaction did not commit
// cannot leave bytes behind that the next piece lands after.
func (s *Service) appendLog(job Job, piece string) (int64, bool, error) {
	truncated := job.LogTruncated

	if piece == "" {
		return job.LogSize, truncated, nil
	}

	text := cleanLog(piece)
	room := s.limits.LogBytes - job.LogSize

	if int64(len(text)) > room {
		text = cutAtRune(text, room)
		truncated = true
	}

	dir := filepath.Join(s.dir, strconv.FormatInt(job.ID, 10))

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, false, fmt.Errorf("jobs: create the job folder: %w", err)
	}

	f, err := os.OpenFile(filepath.Join(dir, logFile), os.O_WRONLY|os.O_CREATE, 0o600)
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

// cutAtRune shortens text to at most limit bytes without cutting a character in two.
func cutAtRune(text string, limit int64) string {
	if limit <= 0 {
		return ""
	}

	cut := int(limit)

	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}

	return text[:cut]
}

// CleanText is the cleaning of a log, for the builder and for the difference files: what comes out is safe to show in a
// page, a terminal and an editor.
func CleanText(text string) string {
	return cleanLog(text)
}
