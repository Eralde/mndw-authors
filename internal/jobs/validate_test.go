package jobs

import (
	"strings"
	"testing"
)

func TestParseSource(t *testing.T) {
	long := "https://git.example.org/" + strings.Repeat("a", 2100)

	for _, tc := range []struct {
		name  string
		raw   string
		local bool
		host  string // wanted host; "" means the address must be refused
	}{
		{"github", "https://github.com/team/ping", false, "github.com"},
		{"gitlab subgroup", "https://gitlab.com/team/sub/ping.git", false, "gitlab.com"},
		{"codeberg", "https://codeberg.org/team/ping", false, "codeberg.org"},
		{"a percent escape of a space", "https://git.example.org/a%20b", false, "git.example.org"},
		{"a punycode host", "https://xn--e1afmkfd.example.org/a", false, "xn--e1afmkfd.example.org"},
		{"http", "http://git.example.org/a", false, ""},
		{"ssh", "ssh://git@git.example.org/a", false, ""},
		{"git protocol", "git://git.example.org/a", false, ""},
		{"ext transport", "ext::sh -c id", false, ""},
		{"a scp-like address", "git@git.example.org:team/ping", false, ""},
		{"a plain path", "/srv/repo", false, ""},
		{"a relative path", "../repo", false, ""},
		{"user info", "https://user:pw@git.example.org/a", false, ""},
		{"a port", "https://git.example.org:8443/a", false, ""},
		{"port 443 written out", "https://git.example.org:443/a", false, ""},
		{"capital letters in the host", "https://Git.Example.org/a", false, ""},
		{"a dot at the end of the host", "https://git.example.org./a", false, ""},
		{"an IPv4 address", "https://93.184.216.34/a", false, ""},
		{"an IPv4 address in hex", "https://0x5db8d822/a", false, ""},
		{"an IPv4 address as a number", "https://1572395042/a", false, ""},
		{"an IPv4 address in octal", "https://0135.0270.0330.042/a", false, ""},
		{"a short IPv4 address", "https://127.1/a", false, ""},
		{"an IPv6 address", "https://[2001:4860::1]/a", false, ""},
		{"a host with one label", "https://localhost/a", false, ""},
		{"a host with an underscore", "https://git_host.example.org/a", false, ""},
		{"a non-ASCII host", "https://гит.example.org/a", false, ""},
		{"a query", "https://git.example.org/a?x=1", false, ""},
		{"an empty query", "https://git.example.org/a?", false, ""},
		{"a fragment", "https://git.example.org/a#x", false, ""},
		{"a space", "https://git.example.org/a b", false, ""},
		{"a line break", "https://git.example.org/a\nb", false, ""},
		{"a backslash", "https://git.example.org/a\\b", false, ""},
		{"a dot segment", "https://git.example.org/a/../b", false, ""},
		{"an encoded dot segment", "https://git.example.org/a/%2e%2e/b", false, ""},
		{"an encoded slash", "https://git.example.org/a%2fb", false, ""},
		{"an encoded control character", "https://git.example.org/a%0ab", false, ""},
		{"an encoded nul", "https://git.example.org/a%00", false, ""},
		{"a broken escape", "https://git.example.org/a%zz", false, ""},
		{"a lone percent", "https://git.example.org/a%", false, ""},
		{"too long", long, false, ""},
		{"empty", "", false, ""},
		{"a file address without development mode", "file:///srv/repo", false, ""},
		{"a file address in development mode", "file:///srv/repo", true, ""},
		{"a file address with a host", "file://host/srv/repo", true, ""},
		{"a file address with a dot segment", "file:///srv/../repo", true, ""},
		{"a file address with an escape", "file:///srv/re%2fpo", true, ""},
	} {
		got, err := ParseSource(tc.raw, tc.local)

		switch {
		case tc.name == "a file address in development mode":
			if err != nil || !got.Local || got.Host != "" || got.URL != tc.raw {
				t.Errorf("%s: %+v %v", tc.name, got, err)
			}
		case tc.host == "" && err == nil:
			t.Errorf("%s: %q must be refused", tc.name, tc.raw)
		case tc.host != "" && (err != nil || got.Host != tc.host || got.URL != tc.raw || got.Local):
			t.Errorf("%s: want host %q, got %+v %v", tc.name, tc.host, got, err)
		}
	}
}

func TestValidateTag(t *testing.T) {
	for tag, ok := range map[string]bool{
		"v1.0.0":                 true,
		"plugin/v1.2.3":          true,
		"1.0":                    true,
		"release_2026+b1":        true,
		"-x":                     false,
		"--upload-pack=x":        false,
		"":                       false,
		"v1 0":                   false,
		"v1*":                    false,
		"v1?":                    false,
		"v1[0]":                  false,
		"v1~2":                   false,
		"v1^{}":                  false,
		"v1:x":                   false,
		"v1@{0}":                 false,
		"v1\\x":                  false,
		"a..b":                   false,
		"a//b":                   false,
		"a/":                     false,
		"a.":                     false,
		"a.lock":                 false,
		"a/.b":                   false,
		"a./b":                   false,
		"/a":                     false,
		".a":                     false,
		"v1\n":                   false,
		"v\u00e9":                false,
		strings.Repeat("a", 129): false,
	} {
		if got := ValidateTag(tag) == nil; got != ok {
			t.Errorf("tag %q: want ok=%v", tag, ok)
		}
	}
}

func TestCleanFolder(t *testing.T) {
	for _, tc := range []struct {
		folder string
		want   string
		ok     bool
	}{
		{"", "", true},
		{".", "", true},
		{"plugins/ping", "plugins/ping", true},
		{"plugins//ping/", "plugins/ping", true},
		{"./plugins/./ping", "plugins/ping", true},
		{"-rf", "-rf", true},
		{"~root", "~root", true},
		{"/etc", "", false},
		{"../x", "", false},
		{"a/../../x", "", false},
		{"a\\b", "", false},
		{" a", "", false},
		{"a\x00b", "", false},
		{"a\u202eb", "", false},
	} {
		got, err := CleanFolder(tc.folder)

		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("folder %q: want %q ok=%v, got %q %v", tc.folder, tc.want, tc.ok, got, err)
		}
	}
}
