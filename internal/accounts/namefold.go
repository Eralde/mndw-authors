package accounts

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var errDisplayName = errors.New("display name must be 1 to 100 characters on one line without control or bidirectional-control characters")

// lookalikes maps what the eye takes for another ASCII letter. "rn" and "vv" come first: at one position the
// replacer takes the earlier pair.
var lookalikes = strings.NewReplacer(
	"rn", "m",
	"vv", "w",
	"0", "o",
	"1", "l",
	"i", "l",
)

// invisible reports a character that adds nothing a reader can see: format characters (zero-width joiners, soft
// hyphen), default-ignorable ones (combining grapheme joiner, Hangul fillers), variation selectors (also the
// Mongolian and the supplementary ones) and the blank Braille pattern. A name that differs from another one only by
// such characters must fold to the same key.
func invisible(r rune) bool {
	return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		unicode.Is(unicode.Variation_Selector, r) || r == 0x2800
}

// foldDisplayName is the key under which display names must be unique. The invisible characters go first, so
// that they cannot keep a combining mark from joining its letter in the normalization that follows; then
// compatibility normalization (full-width letters, ligatures), full case folding, normalization again (folding can
// leave a form that is not normalized), one space between words, and the ASCII look-alikes of lookalikes.
func foldDisplayName(name string) string {
	visible := strings.Map(func(r rune) rune {
		if invisible(r) {
			return -1
		}

		return r
	}, name)

	folded := norm.NFKC.String(cases.Fold().String(norm.NFKC.String(visible)))

	return lookalikes.Replace(strings.Join(strings.Fields(folded), " "))
}

// cleanDisplayName trims a typed display name and checks the rules of the published index: 1 to 100 characters on
// one line, no control and no bidirectional-control characters (the same list as the repository contract). A name
// that folds to nothing, such as one made only of invisible characters, is refused too.
func cleanDisplayName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	length := utf8.RuneCountInString(name)

	if !utf8.ValidString(name) || length < 1 || length > 100 {
		return "", errDisplayName
	}

	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || isBidiControl(r) {
			return "", errDisplayName
		}
	}

	if foldDisplayName(name) == "" {
		return "", errDisplayName
	}

	return name, nil
}

// isBidiControl lists U+061C, U+200E, U+200F, U+202A to U+202E and U+2066 to U+2069.
func isBidiControl(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}
