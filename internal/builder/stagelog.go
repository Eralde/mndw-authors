package builder

import (
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/jobs"
)

const (
	// logHead is how much of the start of a stage's log goes to the service as it is written, and logTail how much of
	// the end is kept for the moment the stage ends. Both are counted after cleaning, which can make a byte three bytes
	// long. Five stages with one line between each fit in the service's cap of 256 KiB, so no stage can push the
	// log of another out of the file, and a stage that prints for its whole time limit still ends with its last lines.
	logHead = 16 << 10
	logTail = 32 << 10
)

// stageLog is the log of one container (its stderr), cleaned, as the job's log gets it: the first logHead bytes at once,
// then one line that says how much is missing, then the last logTail bytes. What lies between is read and dropped; the
// container is never held up and the memory is bounded by the two caps.
type stageLog struct {
	rep Reporter

	mu      sync.Mutex
	head    int
	tail    []byte
	dropped int
	endsNL  bool
	// closed is set when the start is done: it is full, or something went to the end.
	closed bool
	// pending is the start of a character that the last write ended in the middle of.
	pending []byte
}

func (l *stageLog) Write(p []byte) (int, error) {
	n := len(p)

	l.mu.Lock()

	defer l.mu.Unlock()

	p = append(l.pending, p...)

	if k := incomplete(p); k > 0 {
		l.pending = append([]byte(nil), p[len(p)-k:]...)
		p = p[:len(p)-k]
	} else {
		l.pending = nil
	}

	if !l.closed {
		room := logHead - l.head
		first := p[:runeCut(p, room)]
		text := jobs.CleanText(string(first))
		cut := cutAt(text, room)

		if cut > 0 {
			l.rep.Log(text[:cut])

			l.head += cut
			l.endsNL = text[cut-1] == '\n'
		}

		p = p[len(first):]

		// The start is closed as soon as anything goes to the end: a later byte must not join it, or a letter of the
		// last line would stand at the end of the start.
		l.closed = l.head >= logHead || cut < len(text) || len(p) > 0

		l.push(text[cut:])
	}

	// Only the last logTail bytes of a piece can survive, so only they are cleaned, from a character's start.
	if len(p) > logTail {
		start := len(p) - logTail

		for k := 0; k < utf8.UTFMax && start < len(p) && !utf8.RuneStart(p[start]); k++ {
			start++
		}

		l.dropped += start

		p = p[start:]
	}

	l.push(jobs.CleanText(string(p)))

	return n, nil
}

// push keeps text at the end of the tail, and lets the tail grow to twice its cap before it is cut back.
func (l *stageLog) push(text string) {
	l.tail = append(l.tail, text...)

	if len(l.tail) > 2*logTail {
		l.trim()
	}
}

func (l *stageLog) trim() {
	if len(l.tail) <= logTail {
		return
	}

	start := len(l.tail) - logTail

	for start < len(l.tail) && !utf8.RuneStart(l.tail[start]) {
		start++
	}

	l.dropped += start

	l.tail = append(l.tail[:0], l.tail[start:]...)
}

// Close sends the end of the log, behind the line that says how much of the middle is missing.
func (l *stageLog) Close() {
	l.mu.Lock()

	defer l.mu.Unlock()

	l.push(jobs.CleanText(string(l.pending)))
	l.trim()

	if l.dropped > 0 {
		line := fmt.Sprintf("[%d bytes of this stage's log are missing here]\n", l.dropped)

		if !l.endsNL && l.head > 0 {
			line = "\n" + line
		}

		l.rep.Log(line)
	}

	if len(l.tail) > 0 {
		l.rep.Log(string(l.tail))
	}

	l.tail = nil
}

// cutAt is the largest cut of text at or below limit that does not split a character.
func cutAt(text string, limit int) int {
	if len(text) <= limit {
		return len(text)
	}

	cut := limit

	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}

	return cut
}

// incomplete is the length of a character that the bytes end in the middle of, so that a read that splits one does not
// turn it into two replacement characters.
func incomplete(p []byte) int {
	for k := 1; k <= min(3, len(p)); k++ {
		if b := p[len(p)-k]; utf8.RuneStart(b) {
			if b >= 0xC0 && !utf8.FullRune(p[len(p)-k:]) {
				return k
			}

			return 0
		}
	}

	return 0
}

// runeCut is the largest cut of raw bytes at or below limit that does not split a character.
func runeCut(p []byte, limit int) int {
	n := min(len(p), limit)

	for k := 0; k < utf8.UTFMax && n > 0 && n < len(p) && !utf8.RuneStart(p[n]); k++ {
		n--
	}

	return n
}
