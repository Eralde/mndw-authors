package i18n

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/mail"
)

var verbs = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z%]`)

func TestLanguagesHaveTheSameKeysAndVerbs(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	en, ru := c.texts["en"], c.texts["ru"]

	for key, text := range en {
		other, ok := ru[key]

		if !ok {
			t.Errorf("key %q has no Russian text", key)

			continue
		}

		if text == "" || other == "" {
			t.Errorf("key %q has an empty text", key)
		}

		if len(verbs.FindAllString(text, -1)) != len(verbs.FindAllString(other, -1)) {
			t.Errorf("key %q takes different arguments in en and ru", key)
		}
	}

	for key := range ru {
		if _, ok := en[key]; !ok {
			t.Errorf("key %q has no English text", key)
		}
	}
}

func TestTranslator(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	if got := c.Translator("ru").T("home.title"); got != c.texts["ru"]["home.title"] {
		t.Errorf("Russian text expected, got %q", got)
	}

	if got := c.Translator("de").T("home.title"); got != c.texts["en"]["home.title"] {
		t.Errorf("an unknown language must fall back to English, got %q", got)
	}

	if got := c.Translator("en").T("no.such.key"); got != "no.such.key" {
		t.Errorf("a missing key must come back as itself, got %q", got)
	}
}

func TestMatch(t *testing.T) {
	cases := map[string]string{
		"":                        "en",
		"ru":                      "ru",
		"ru-RU,ru;q=0.9,en;q=0.8": "ru",
		"en-US,en;q=0.9,ru;q=0.8": "en",
		"de;q=0.9,ru;q=0.5":       "ru",
		"fr, de":                  "en",
		"ru;q=0, en;q=0.1":        "en",
		"ru;q=nonsense":           "en",
		"en;q=0.4, ru;q=0.6":      "ru",
		"*":                       "en",
		"  RU  ":                  "ru",
	}

	for header, want := range cases {
		if got := Match(header); got != want {
			t.Errorf("Match(%q) = %q, want %q", header, got, want)
		}
	}
}

func TestLetterSubjectsAreLongEnoughForTheProvider(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	for lang, texts := range c.texts {
		found := 0

		for key, text := range texts {
			if !strings.HasPrefix(key, "letter.") || !strings.HasSuffix(key, ".subject") {
				continue
			}

			found++

			if n := utf8.RuneCountInString(text); n < mail.MinSubjectLength {
				t.Errorf("%s %s: the subject has %d characters, the provider needs %d", lang, key, n, mail.MinSubjectLength)
			}
		}

		if found == 0 {
			t.Errorf("%s: no letter subject found; the test looks for the wrong keys", lang)
		}
	}
}
