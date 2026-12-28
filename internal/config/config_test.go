package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const secretValue = "s3cret-value-1234"

var totpKeyValue = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

func writeFile(t *testing.T, name, content string, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)

	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestLoadDevAloneNeedsNothingElse(t *testing.T) {
	s, err := Load([]string{"--dev"})
	if err != nil {
		t.Fatal(err)
	}

	if !s.Dev || !s.SignupOpen || s.DataDir != "" || s.OutboxDir != "" {
		t.Errorf("a temporary database and the default outbox are expected: %+v", s)
	}

	if s.BaseURL != "http://"+DefaultListen || s.MailFrom == "" {
		t.Errorf("development defaults are missing: %+v", s)
	}
}

func TestLoadOrder(t *testing.T) {
	configPath := writeFile(t, "config.json", `{
		"listen": "127.0.0.1:9000",
		"base_url": "https://from-file.example.org/",
		"data_dir": "/var/lib/from-file",
		"mail_from": "authors@example.org",
		"mail_project_id": "project-1"
	}`, 0o644)
	secretsPath := writeFile(t, "secrets.env", "# comment\n\nMAIL_API_KEY = "+secretValue+"\nADMIN_TOTP_KEY="+totpKeyValue+"\n", 0o600)

	s, err := Load([]string{"--config", configPath, "--secrets", secretsPath, "--listen", "127.0.0.1:9100"})
	if err != nil {
		t.Fatal(err)
	}

	if s.Listen != "127.0.0.1:9100" {
		t.Errorf("a flag must beat the config file, got listen %q", s.Listen)
	}

	if s.BaseURL != "https://from-file.example.org" || s.DataDir != "/var/lib/from-file" {
		t.Errorf("the config file must beat the defaults (and lose its trailing slash): %+v", s)
	}

	if s.MailAPIKey.Reveal() != secretValue {
		t.Error("the secrets file must provide the key")
	}

	if got, keyErr := s.AdminTOTPKeyBytes(); keyErr != nil || string(got) != "0123456789abcdef0123456789abcdef" {
		t.Errorf("the secrets file must provide the authenticator encryption key: %v", keyErr)
	}
}

func TestReservedPluginNamesAreTheDefaultsAndTheConfigNames(t *testing.T) {
	defaults, err := Load([]string{"--dev"})
	if err != nil {
		t.Fatal(err)
	}

	if len(defaults.ReservedPluginNames) == 0 || defaults.ReservedPluginNames[0] != "admin" {
		t.Fatalf("default reserved plugin names are missing: %v", defaults.ReservedPluginNames)
	}

	path := writeFile(t, "reserved.json", `{"reserved_plugin_names": ["private-name", "team-tools"]}`, 0o644)
	configured, err := Load([]string{"--dev", "--config", path})
	if err != nil {
		t.Fatal(err)
	}

	want := append(append([]string(nil), defaults.ReservedPluginNames...), "private-name", "team-tools")

	if !slices.Equal(configured.ReservedPluginNames, want) {
		t.Fatalf("config reserved names are added to the defaults: %v, want %v", configured.ReservedPluginNames, want)
	}
}

func TestSignupOpenIsFalseByDefaultAndDevelopmentCanCloseIt(t *testing.T) {
	prodArgs := []string{
		"--config", writeFile(t, "default.json", `{"mail_from": "authors@example.org"}`, 0o644),
		"--base-url", "https://authors.example.org",
		"--data-dir", "/var/lib/mndw-authors",
	}
	prod, err := Load(prodArgs)
	if err != nil {
		t.Fatal(err)
	}

	if prod.SignupOpen {
		t.Error("sign-up must be closed by default")
	}

	closedConfig := writeFile(t, "closed.json", `{"signup_open": false}`, 0o644)
	dev, err := Load([]string{"--dev", "--config", closedConfig})
	if err != nil {
		t.Fatal(err)
	}

	if dev.SignupOpen {
		t.Error("an explicit config value must override the --dev default")
	}
}

func TestLoadRefuses(t *testing.T) {
	prod := []string{"--base-url", "https://authors.example.org", "--data-dir", "/var/lib/mndw-authors"}
	worldReadable := writeFile(t, "secrets.env", "MAIL_API_KEY="+secretValue+"\n", 0o644)
	groupReadable := writeFile(t, "secrets.env", "MAIL_API_KEY="+secretValue+"\n", 0o640)
	secretWithoutKey := writeFile(t, "secrets.env", secretValue+"\n", 0o600)
	unknownKey := writeFile(t, "secrets.env", secretValue+"=x\n", 0o600)
	devInFile := writeFile(t, "config.json", `{"dev": true}`, 0o644)
	signupOpenInProduction := writeFile(t, "open.json", `{"signup_open": true}`, 0o644)
	secretInFile := writeFile(t, "config.json", `{"mail_api_key": "`+secretValue+`"}`, 0o644)
	keyFile := writeFile(t, "secrets.env", "MAIL_API_KEY="+secretValue+"\n", 0o600)
	devTOTPKey := writeFile(t, "totp.env", "ADMIN_TOTP_KEY="+totpKeyValue+"\n", 0o600)
	badTOTPKey := writeFile(t, "bad-totp.env", "ADMIN_TOTP_KEY=not-base64\n", 0o600)
	quotedKey := writeFile(t, "secrets.env", `MAIL_API_KEY="`+secretValue+`"`+"\n", 0o600)
	spacedKey := writeFile(t, "secrets.env", "MAIL_API_KEY="+secretValue+" "+secretValue+"\n", 0o600)
	projectOnly := writeFile(t, "project.json", `{"mail_from": "authors@example.org", "mail_project_id": "project-1"}`, 0o644)
	keyOnly := writeFile(t, "from.json", `{"mail_from": "authors@example.org"}`, 0o644)
	spacedProject := writeFile(t, "spaced.json", `{"mail_from": "authors@example.org", "mail_project_id": "project 1"}`, 0o644)

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"production has no data folder", []string{"--base-url", "https://a.example.org"}, "data_dir: required without --dev"},
		{"production has no base address", []string{"--data-dir", "/var/lib/x"}, "base_url: required"},
		{"production over plain http", []string{"--base-url", "http://a.example.org", "--data-dir", "/var/lib/x"}, "needs --dev"},
		{"production with an outbox", append([]string{"--outbox-dir", "/tmp/outbox"}, prod...), "outbox_dir"},
		{"production with a relative data folder", []string{"--base-url", "https://a.example.org", "--data-dir", "x"}, "absolute"},
		{"development on a public address", []string{"--dev", "--listen", "0.0.0.0:8080"}, "loopback"},
		{"development on all interfaces", []string{"--dev", "--listen", ":8080"}, "loopback"},
		{"--dev in the config file", append([]string{"--config", devInFile}, prod...), `unknown field "dev"`},
		{"open sign-up without a mail sender", append([]string{"--config", signupOpenInProduction}, prod...), "signup_open: needs mail"},
		{"a project id without a key", append([]string{"--config", projectOnly}, prod...), "MAIL_API_KEY: required"},
		{"a key without a project id", append([]string{"--config", keyOnly, "--secrets", keyFile}, prod...), "mail_project_id: required"},
		{"a project id with a space", append([]string{"--config", spacedProject, "--secrets", keyFile}, prod...), "mail_project_id: must not hold spaces"},
		{"a mail key with --dev", []string{"--dev", "--secrets", keyFile}, "MAIL_API_KEY: --dev writes letters to files"},
		{"an authenticator key with --dev", []string{"--dev", "--secrets", devTOTPKey}, "ADMIN_TOTP_KEY: --dev uses its fixed test key"},
		{"an invalid authenticator key", append([]string{"--secrets", badTOTPKey}, prod...), "ADMIN_TOTP_KEY: must be base64 for 32 random bytes"},
		{"a project id with --dev", []string{"--dev", "--config", projectOnly}, "mail_project_id: --dev writes letters to files"},
		{"a quoted key", append([]string{"--secrets", quotedKey}, prod...), "line 1: MAIL_API_KEY must not hold quotes"},
		{"a key with a space", append([]string{"--secrets", spacedKey}, prod...), "line 1: MAIL_API_KEY must not hold quotes"},
		{"a secret in the config file", append([]string{"--config", secretInFile}, prod...), "unknown field"},
		{"a secrets file the world can read", append([]string{"--secrets", worldReadable}, prod...), "chmod 600"},
		{"a secrets file the group can read", append([]string{"--secrets", groupReadable}, prod...), "chmod 600"},
		{"a secrets line without a key", append([]string{"--secrets", secretWithoutKey}, prod...), "line 1: expected KEY=VALUE"},
		{"a secrets file with an unknown key", append([]string{"--secrets", unknownKey}, prod...), "line 1: unknown key"},
		{"a bad listen address", []string{"--dev", "--listen", "nonsense"}, "host:port"},
		{"an unexpected argument", []string{"--dev", "extra"}, "unexpected argument"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(tc.args)
			if err == nil {
				t.Fatal("expected a refusal")
			}

			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not say %q", err, tc.want)
			}

			if strings.Contains(err.Error(), secretValue) {
				t.Errorf("the error shows a secret: %q", err)
			}
		})
	}
}

func TestLoadProductionAccepted(t *testing.T) {
	s, err := Load([]string{
		"--base-url", "https://authors.example.org",
		"--data-dir", "/var/lib/mndw-authors",
		"--config", writeFile(t, "config.json", `{"mail_from": "authors@example.org"}`, 0o644),
	})
	if err != nil {
		t.Fatal(err)
	}

	if s.Dev || s.BaseURL != "https://authors.example.org" {
		t.Errorf("unexpected settings: %+v", s)
	}

	if s.MailEnabled() || s.SignupOpen {
		t.Errorf("without the mail settings the service starts with no letters and closed sign-up: %+v", s)
	}
}

func TestLoadMail(t *testing.T) {
	prod := []string{"--base-url", "https://authors.example.org", "--data-dir", "/var/lib/mndw-authors"}
	both := writeFile(t, "both.json", `{"mail_from": "authors@example.org", "mail_project_id": "project-1", "signup_open": true}`, 0o644)
	keyFile := writeFile(t, "secrets.env", "MAIL_API_KEY="+secretValue+"\n", 0o600)

	s, err := Load(append([]string{"--config", both, "--secrets", keyFile}, prod...))
	if err != nil {
		t.Fatal(err)
	}

	if !s.MailEnabled() || !s.SignupOpen || s.MailProjectID != "project-1" || s.MailAPIKey.Reveal() != secretValue {
		t.Errorf("a project id and a key must turn the provider on and allow open sign-up: %+v", s)
	}

	s, err = Load([]string{"--dev"})
	if err != nil {
		t.Fatal(err)
	}

	if s.MailEnabled() {
		t.Error("development letters are files, never the provider")
	}
}

func TestDevRefusalNamesOnlyTheSettingThatIsSet(t *testing.T) {
	keyFile := writeFile(t, "secrets.env", "MAIL_API_KEY="+secretValue+"\n", 0o600)

	_, err := Load([]string{"--dev", "--secrets", keyFile})
	if err == nil || strings.Contains(err.Error(), "mail_project_id") {
		t.Errorf("the refusal names the key only: %v", err)
	}
}

func TestLoadHelp(t *testing.T) {
	_, err := Load([]string{"--help"})
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("want flag.ErrHelp, got %v", err)
	}

	if !strings.Contains(Usage(), "--dev") || !strings.Contains(Usage(), "admin grant") || !strings.Contains(Usage(), "account export") {
		t.Error("the usage text must list flags and operator commands")
	}
}

func TestSecretIsNeverPrinted(t *testing.T) {
	s := Settings{MailAPIKey: NewSecret(secretValue), AdminTOTPKey: NewSecret(totpKeyValue), Listen: DefaultListen}

	var logged bytes.Buffer

	slog.New(slog.NewTextHandler(&logged, nil)).Info("settings", "settings", s, "key", s.MailAPIKey)

	asJSON, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}

	// A holder with an unexported field: fmt cannot call the methods of the secret there.
	holder := struct{ key Secret }{NewSecret(secretValue)}

	outputs := []string{
		fmt.Sprintf("%v %+v %#v", holder, holder, &holder),
		fmt.Sprintf("%v", s),
		fmt.Sprintf("%+v", s),
		fmt.Sprintf("%#v", s),
		fmt.Sprintf("%s %q %x", s.MailAPIKey, s.MailAPIKey, s.MailAPIKey),
		string(asJSON),
		logged.String(),
	}

	for _, out := range outputs {
		if strings.Contains(out, secretValue) {
			t.Errorf("a secret was printed: %q", out)
		}
	}
}

const builderToken = "0123456789abcdef0123456789abcdef-builder"

func productionFiles(t *testing.T, config, secrets string) []string {
	t.Helper()

	return []string{
		"--config", writeFile(t, "config.json", `{"base_url": "https://authors.example.org", "data_dir": "/var/lib/authors", "mail_from": "authors@example.org"`+config+`}`, 0o644),
		"--secrets", writeFile(t, "secrets.env", secrets, 0o600),
	}
}

func TestTheBuilderSocketNeedsItsTokenAndTheTokenIsNeverShown(t *testing.T) {
	s, err := Load(productionFiles(t, `, "jobs_socket_group": "mndw-jobs"`, "BUILDER_TOKEN="+builderToken+"\n"))
	if err != nil {
		t.Fatal(err)
	}

	if s.JobsSocket != DefaultJobsSocket || s.JobsSocketGroup != "mndw-jobs" || s.BuilderToken.Reveal() != builderToken {
		t.Fatalf("the token opens the socket at its default path: %+v", s)
	}

	if strings.Contains(fmt.Sprintf("%v %+v %#v", s, s, s), builderToken) {
		t.Fatal("the token must not print")
	}

	for name, tc := range map[string]struct {
		config, secrets, want string
	}{
		"a socket without a token":        {`, "jobs_socket": "/run/x/jobs.sock"`, "", "needs BUILDER_TOKEN"},
		"a group without a token":         {`, "jobs_socket_group": "g"`, "", "needs BUILDER_TOKEN"},
		"a short token":                   {"", "BUILDER_TOKEN=short\n", "at least 32 characters"},
		"the published development token": {"", "BUILDER_TOKEN=" + DevBuilderToken + "\n", "published development token"},
		"a relative socket":               {`, "jobs_socket": "jobs.sock"`, "BUILDER_TOKEN=" + builderToken + "\n", "absolute path"},
		"a socket path that is too long":  {`, "jobs_socket": "/` + strings.Repeat("a", 120) + `"`, "BUILDER_TOKEN=" + builderToken + "\n", "absolute path"},
	} {
		if _, err := Load(productionFiles(t, tc.config, tc.secrets)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
}

func TestDevelopmentHasTheFixedTokenAndRefusesItsOwn(t *testing.T) {
	s, err := Load([]string{"--dev"})
	if err != nil || s.BuilderToken.Reveal() != DevBuilderToken || len(DevBuilderToken) < MinBuilderTokenLength {
		t.Fatalf("--dev uses the fixed token: %+v %v", s, err)
	}

	secrets := writeFile(t, "secrets.env", "BUILDER_TOKEN="+builderToken+"\n", 0o600)

	if _, err = Load([]string{"--dev", "--secrets", secrets}); err == nil || !strings.Contains(err.Error(), "BUILDER_TOKEN: --dev uses its fixed token") {
		t.Fatalf("--dev must refuse a token of its own: %v", err)
	}

	group := writeFile(t, "config.json", `{"jobs_socket_group": "g"}`, 0o644)

	if _, err = Load([]string{"--dev", "--config", group}); err == nil || !strings.Contains(err.Error(), "jobs_socket_group") {
		t.Fatalf("--dev must refuse a socket group: %v", err)
	}
}

func TestADevelopmentSwitchCannotComeFromAFile(t *testing.T) {
	// A server that is not started with the --dev flag cannot take local sources: no file key turns development mode
	// on or lets a local address through, and the strict reader refuses a key it does not know.
	for _, key := range []string{`"dev": true`, `"allow_local": true`, `"allow_file_sources": true`, `"development": true`, `"jobs_dev": true`} {
		config := writeFile(t, "config.json", `{"base_url": "https://authors.example.org", "data_dir": "/var/lib/authors", "mail_from": "authors@example.org", `+key+`}`, 0o644)

		if _, err := Load([]string{"--config", config}); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s must be refused by the config file: %v", key, err)
		}
	}

	secrets := writeFile(t, "secrets.env", "DEV=1\n", 0o600)

	if _, err := Load([]string{"--secrets", secrets}); err == nil {
		t.Error("a development key in the secrets file must be refused")
	}

	s, err := Load(productionFiles(t, "", ""))
	if err != nil || s.Dev {
		t.Fatalf("without the flag the settings are not development: %+v %v", s, err)
	}
}

func TestSubmissionsPerDayIsAnOptionalBoundedNumber(t *testing.T) {
	for file, want := range map[string]int{`{}`: 0, `{"submissions_per_day": 4}`: 4} {
		settings, err := Load([]string{"--dev", "--config", writeFile(t, "limit.json", file, 0o644)})
		if err != nil || settings.SubmissionsPerDay != want {
			t.Errorf("%s: got %d, %v", file, settings.SubmissionsPerDay, err)
		}
	}

	for _, file := range []string{`{"submissions_per_day": 0}`, `{"submissions_per_day": -1}`, `{"submissions_per_day": 1001}`, `{"submissions_per_day": "ten"}`} {
		if _, err := Load([]string{"--dev", "--config", writeFile(t, "limit.json", file, 0o644)}); err == nil {
			t.Errorf("%s must be refused", file)
		}
	}
}
