package accounts

import (
	"strings"
	"testing"
)

func TestDisplayNameFold(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{"compatibility forms", "Ａnn ﬁ", "ann fl"},
		{"full case folding", "Straße", "strasse"},
		{"look-alike ASCII", "RN VV 0 1 I", "m w o l l"},
		{"invisible format characters", "A\u200bnn\u00ad", "ann"},
		{"one space between words", "Ann \u00a0  Lee", "ann lee"},
		{"joiner then combining mark", "Jose\u200d\u0301", "jos\u00e9"},
		{"the accented name itself", "Jos\u00e9", "jos\u00e9"},
	}

	// Each of these is invisible, and "Alice" with one of them inside must fold to the key of "Alice".
	for name, r := range map[string]rune{
		"combining grapheme joiner": 0x034f,
		"variation selector 16":     0xfe0f,
		"hangul choseong filler":    0x115f,
		"mongolian selector":        0x180b,
		"braille blank":             0x2800,
		"hangul filler":             0x3164,
		"supplementary selector":    0xe0100,
		"hangul jungseong filler":   0x1160,
		"halfwidth hangul filler":   0xffa0,
		"tag letter":                0xe0041,
		"soft hyphen":               0x00ad,
		"word joiner":               0x2060,
		"zero width no-break space": 0xfeff,
	} {
		cases = append(cases, struct{ name, input, want string }{name + " inside", "Al" + string(r) + "ice", foldDisplayName("Alice")})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := foldDisplayName(tc.input); got != tc.want {
				t.Errorf("foldDisplayName(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestDisplayNameRules(t *testing.T) {
	cases := []struct {
		name  string
		value string
		valid bool
	}{
		{"one character", "x", true},
		{"one hundred characters", strings.Repeat("я", 100), true},
		{"one hundred and one", strings.Repeat("x", 101), false},
		{"empty", "", false},
		{"spaces only", "   ", false},
		{"only invisible characters", "\u200b", false},
		{"only the hangul filler", "\u3164", false},
		{"only the braille blank", "\u2800", false},
		{"only a variation selector", "\ufe0f", false},
		{"only a combining grapheme joiner", "\u034f", false},
		{"only a supplementary selector", "\U000e0100", false},
		{"invisible characters and spaces", " \u3164 \u2800 ", false},
		{"newline inside", "two\nlines", false},
		{"tab inside", "two\tcolumns", false},
		{"line separator", "two\u2028lines", false},
		{"paragraph separator", "two\u2029lines", false},
		{"next line", "two\u0085lines", false},
		{"arabic letter mark", "a\u061cb", false},
		{"left-to-right mark", "a\u200eb", false},
		{"right-to-left mark", "a\u200fb", false},
		{"embedding start", "a\u202ab", false},
		{"override end", "a\u202eb", false},
		{"isolate start", "a\u2066b", false},
		{"isolate end", "a\u2069b", false},
		{"just after the override range", "a\u202fb", true},
		{"just after the isolate range", "a\u206ab", true},
		{"invalid UTF-8", "a\xffb", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cleanDisplayName(tc.value)
			if (err == nil) != tc.valid {
				t.Errorf("valid=%t for %q, want %t", err == nil, tc.value, tc.valid)
			}
		})
	}
}

func TestAuthorIDRule(t *testing.T) {
	cases := map[string]bool{
		"a":                     true,
		"0day":                  true,
		"ann-lee-2":             true,
		strings.Repeat("a", 64): true,
		strings.Repeat("a", 65): false,
		"":                      false,
		"-ann":                  false,
		"Ann":                   false,
		"ann lee":               false,
		"ann_lee":               false,
		"änn":                   false,
		"ann\n":                 false,
	}

	for id, valid := range cases {
		if (validateAuthorID(id) == nil) != valid {
			t.Errorf("validateAuthorID(%q) valid=%t, want %t", id, !valid, valid)
		}
	}
}

func TestEmailComparisonForm(t *testing.T) {
	address, key, err := normalizeEmail("  Ann.Lee@EXAMPLE.Org\t")
	if err != nil || address != "Ann.Lee@example.org" || key != "ann.lee@example.org" {
		t.Errorf("want the letter address with a lower-case domain and the whole address lower-cased as the key, got %q %q %v", address, key, err)
	}
}

func TestAddressesTheServiceDoesNotTake(t *testing.T) {
	longLocal := strings.Repeat("a", 64)
	atLimit := longLocal + "@" + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 57) + ".org"

	if len(atLimit) != 254 {
		t.Fatalf("the control address is %d bytes, want 254", len(atLimit))
	}

	if _, _, err := normalizeEmail(atLimit); err != nil {
		t.Errorf("an address of 254 bytes must be accepted: %v", err)
	}

	for name, bad := range map[string]string{
		"empty":                        "",
		"no at":                        "ann",
		"no domain":                    "ann@",
		"no local part":                "@example.org",
		"display name":                 "Ann <ann@example.org>",
		"quoted local part":            `"a b"@example.org`,
		"line break":                   "a@b.org\r\nBcc: x@y.org",
		"kelvin sign":                  "\u212aate@example.org",
		"dotted capital I":             "v\u0130ctim@example.org",
		"non-ASCII domain":             "ann@exampl\u00e9.org",
		"non-ASCII local part":         "\u00e9a@example.org",
		"one byte over the limit":      "a" + atLimit,
		"a very long address":          strings.Repeat("a", 900_000) + "@example.org",
		"domain without a dot":         "a@localhost",
		"IP literal":                   "a@[127.0.0.1]",
		"IPv6 literal":                 "a@[::1]",
		"IPv4 address as the domain":   "a@127.0.0.1",
		"domain starting with a dot":   "a@.example.org",
		"domain ending with a dot":     "a@example.org.",
		"two dots in the domain":       "a@example..org",
		"domain with an empty label":   "a@.org",
		"address with a trailing note": "a@example.org (home)",
	} {
		t.Run(name, func(t *testing.T) {
			if address, key, err := normalizeEmail(bad); err == nil {
				t.Errorf("%.60q must be refused, got %.60q %.60q", bad, address, key)
			}
		})
	}
}

func TestPasswordLength(t *testing.T) {
	for password, valid := range map[string]bool{
		strings.Repeat("я", 9):   false,
		strings.Repeat("я", 10):  true,
		strings.Repeat("я", 200): true,
		strings.Repeat("я", 201): false,
		"a\xffbcdefghij":         false,
	} {
		if validPassword(password) != valid {
			t.Errorf("validPassword(%q) = %t, want %t", password, !valid, valid)
		}
	}
}
