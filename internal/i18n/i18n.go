// Package i18n holds the text catalog. Every text a page or a letter shows has a key; English is the source and
// the fallback, Russian is a full translation. The wording is a placeholder until the text pass.
package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

//go:embed texts/*.json
var textFiles embed.FS

// Languages lists the supported languages, the default first.
var Languages = []string{"en", "ru"}

// Catalog maps a language and a key to a text.
type Catalog struct {
	texts map[string]map[string]string
}

// Load reads the embedded catalog.
func Load() (*Catalog, error) {
	c := &Catalog{texts: map[string]map[string]string{}}

	for _, lang := range Languages {
		data, err := textFiles.ReadFile("texts/" + lang + ".json")
		if err != nil {
			return nil, fmt.Errorf("read the %s texts: %w", lang, err)
		}

		var m map[string]string

		if err := json.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("parse the %s texts: %w", lang, err)
		}

		c.texts[lang] = m
	}

	return c, nil
}

// Translator returns the translator for a language; an unknown language gets English.
func (c *Catalog) Translator(lang string) *Translator {
	if _, ok := c.texts[lang]; !ok {
		lang = Languages[0]
	}

	return &Translator{catalog: c, lang: lang}
}

// Translator looks texts up for one language.
type Translator struct {
	catalog *Catalog
	lang    string
}

// Lang is the language of the translator.
func (t *Translator) Lang() string {
	return t.lang
}

// T returns the text for a key, formatted with args when there are any. A key missing in the language falls back
// to English; a key missing everywhere comes back as itself, so a typo shows on the page and not as an empty hole.
func (t *Translator) T(key string, args ...any) string {
	text, ok := t.catalog.texts[t.lang][key]

	if !ok {
		text, ok = t.catalog.texts[Languages[0]][key]
	}

	if !ok {
		return key
	}

	if len(args) == 0 {
		return text
	}

	return fmt.Sprintf(text, args...)
}

// Match picks the supported language that an Accept-Language header prefers; with no usable entry it is English.
func Match(header string) string {
	type choice struct {
		lang string
		q    float64
	}

	var choices []choice

	for _, part := range strings.Split(header, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		tag, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")

		q := 1.0

		if p := strings.TrimSpace(params); strings.HasPrefix(p, "q=") {
			v, err := strconv.ParseFloat(strings.TrimPrefix(p, "q="), 64)
			if err != nil {
				continue
			}

			q = v
		}

		for _, lang := range Languages {
			if tag == lang && q > 0 {
				choices = append(choices, choice{lang: lang, q: q})
			}
		}
	}

	if len(choices) == 0 {
		return Languages[0]
	}

	sort.SliceStable(choices, func(i, j int) bool { return choices[i].q > choices[j].q })

	return choices[0].lang
}
