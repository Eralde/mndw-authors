package builder

import (
	"fmt"
	"strings"
	"testing"
)

// writeAll feeds text to a stage log in pieces of the given size and returns what the job's log got.
func writeAll(text string, piece int) string {
	rep := &fakeReporter{}
	l := &stageLog{rep: rep}

	for len(text) > 0 {
		n := min(piece, len(text))

		_, _ = l.Write([]byte(text[:n]))

		text = text[n:]
	}

	l.Close()

	return rep.log.String()
}

func numbered(bytes int) string {
	var b strings.Builder

	for i := 0; b.Len() < bytes; i++ {
		fmt.Fprintf(&b, "line %07d\n", i)
	}

	return b.String()
}

// What a stage logs is kept whole while it is short, and kept at both ends when it is not: the start live, one line
// that says how much is missing, the end. The caps hold after cleaning.
func TestStageLogKeepsBothEndsOfALongLog(t *testing.T) {
	for name, tc := range map[string]struct {
		text  string
		piece int
		whole bool
	}{
		"a short log is whole":                     {text: "one\ntwo\n", piece: 3, whole: true},
		"a log that fills the start only":          {text: numbered(logHead), piece: 1000, whole: true},
		"a log between the start and the two caps": {text: numbered(logHead + logTail - 100), piece: 4096, whole: true},
		"200 KiB in pieces":                        {text: numbered(200 << 10), piece: 8192},
		"2 MiB in pieces of 64 KiB":                {text: numbered(2 << 20), piece: 64 << 10},
		"2 MiB in one piece":                       {text: numbered(2 << 20), piece: 2 << 20},
		"100 KiB a byte at a time":                 {text: numbered(100 << 10), piece: 1},
	} {
		t.Run(name, func(t *testing.T) {
			got := writeAll(tc.text, tc.piece)

			if tc.whole {
				if got != tc.text {
					t.Fatalf("a log of %d bytes comes out as %d bytes and differs", len(tc.text), len(got))
				}

				return
			}

			// The middle is one line of its own, on a line of its own.
			line := fmt.Sprintf("[%d bytes of this stage's log are missing here]\n", len(tc.text)-logHead-logTail)

			if !strings.HasPrefix(got, tc.text[:logHead]) || !strings.HasSuffix(got, tc.text[len(tc.text)-logTail:]) ||
				!strings.Contains(got, "\n"+line) || len(got) > logHead+len(line)+logTail+1 {
				t.Fatalf("the log is %d bytes; wanted both ends and %q", len(got), line)
			}
		})
	}
}

// Cleaning can make one byte three: the caps are counted on what is kept, not on what the container wrote.
func TestStageLogCapsHoldAfterCleaning(t *testing.T) {
	for name, raw := range map[string]string{
		"control characters":      strings.Repeat("\x01", 300<<10),
		"bytes that are no UTF-8": strings.Repeat("\xff\xfe", 150<<10),
		"escape codes":            strings.Repeat("\x1b[31m", 50<<10),
	} {
		t.Run(name, func(t *testing.T) {
			for _, piece := range []int{1 << 10, len(raw)} {
				got := writeAll(raw, piece)

				if len(got) > logHead+logTail+100 {
					t.Fatalf("pieces of %d: the log is %d bytes", piece, len(got))
				}

				if strings.ContainsAny(got, "\x01\x1b") {
					t.Fatalf("pieces of %d: the log has a control character", piece)
				}
			}
		})
	}
}

// A cut never lands inside a character, at the end of the start or at the start of the end.
func TestStageLogCutsBetweenCharacters(t *testing.T) {
	got := writeAll(strings.Repeat("é", 100<<10), 3001)

	for i, r := range got {
		if r == '\uFFFD' {
			t.Fatalf("a cut character at byte %d", i)
		}
	}
}

// Characters of two, three and four bytes fall on every kind of boundary: at the end of the start, at the start of the end,
// at the end of a write. Nothing in the log is a replacement character, a log that lost nothing is the text, and a log
// that lost the middle is a start and an end of the text.
func TestStageLogNeverCutsACharacterOrMovesALetter(t *testing.T) {
	for _, char := range []string{"ж", "€", "你", "😀"} {
		for shift := range 5 {
			for _, size := range []int{20 << 10, 100 << 10} {
				text := strings.Repeat("a", shift) + strings.Repeat(char, size/len(char))

				for _, piece := range []int{1, 3, 5, 4093, 1 << 20} {
					got := writeAll(text, piece)

					if strings.ContainsRune(got, '\uFFFD') {
						t.Fatalf("%q shift %d size %d pieces %d: a character was cut", char, shift, size, piece)
					}

					if len(text) <= logHead+logTail {
						if got != text {
							t.Fatalf("%q shift %d size %d pieces %d: a log that lost nothing differs", char, shift, size, piece)
						}

						continue
					}

					start, rest, found := strings.Cut(got, "[")
					line, end, foundEnd := strings.Cut(rest, "]\n")

					start = strings.TrimSuffix(start, "\n")

					if !found || !foundEnd || !strings.HasPrefix(text, start) || !strings.HasSuffix(text, end) ||
						len(start) > logHead || len(end) > logTail {
						t.Fatalf("%q shift %d size %d pieces %d: the ends are not ends of the text", char, shift, size, piece)
					}

					// Every byte is in the start, in the end or in the count of the line: none is lost inside a character.
					if want := fmt.Sprintf("%d bytes of this stage's log are missing here", len(text)-len(start)-len(end)); line != want {
						t.Fatalf("%q shift %d size %d pieces %d: the line says %q, want %q", char, shift, size, piece, line, want)
					}
				}
			}
		}
	}
}

// When the start has room for one byte only and the next write begins with a longer character, the start is closed: the
// first letter of the next write does not jump into it.
func TestStageLogClosesTheStartWhenAnythingGoesToTheEnd(t *testing.T) {
	rep := &fakeReporter{}
	l := &stageLog{rep: rep}

	_, _ = l.Write([]byte(strings.Repeat("a", logHead-1)))
	_, _ = l.Write([]byte("ж middle\n"))
	_, _ = l.Write([]byte("ERROR: the reason\n"))

	l.Close()

	want := strings.Repeat("a", logHead-1) + "ж middle\nERROR: the reason\n"

	if got := rep.log.String(); got != want {
		t.Fatalf("the log ends %q, want %q", got[len(got)-30:], want[len(want)-30:])
	}
}
