// Package config reads the service's settings.
//
// The order, from the weakest source to the strongest:
//
//  1. built-in defaults;
//  2. the config file (JSON, --config), which holds no secrets;
//  3. the secrets file (KEY=VALUE lines, --secrets), the only source of secrets: a flag would show a secret in
//     the process list, and the config file may be copied around or shown in a bug report;
//  4. flags, which override the config file for the settings that have one.
//
// Config file keys: listen, base_url, data_dir, outbox_dir, mail_from, mail_project_id, signup_open,
// reserved_plugin_names, jobs_socket, jobs_socket_group, submissions_per_day. Secrets file keys: MAIL_API_KEY, ADMIN_TOTP_KEY and
// BUILDER_TOKEN.
// Flags: see Usage. The shutdown time and the request body cap are constants of the program, not settings.
//
// Development settings (a temporary database, letters written to a folder, plain http) need --dev, and --dev
// is a flag only: a config file that carried it could be copied to the server by mistake. Without --dev these
// settings are refused, not ignored.
package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// DefaultListen is where the service listens when nothing else is set.
	DefaultListen = "127.0.0.1:8080"
	// DatabaseFile is the SQLite file inside the data folder.
	DatabaseFile = "authors.db"

	// The reserved .invalid top-level domain cannot be a real address.
	devMailFrom = "mndw authors (development) <authors@localhost.invalid>"

	secretMailAPIKey   = "MAIL_API_KEY"
	secretAdminTOTPKey = "ADMIN_TOTP_KEY"
	secretBuilderToken = "BUILDER_TOKEN"

	// DefaultJobsSocket is where the builder's socket is made when a token is set and the file names no other path.
	DefaultJobsSocket = "/run/mndw-authors/jobs.sock"
	// DevBuilderToken is the worker token of a development run. It is public: it only lets a program on the same
	// machine use the builder socket of a server that runs with --dev, which listens on the user's own data folder.
	DevBuilderToken = "mndw-authors-development-builder-token-not-secret"

	// MinBuilderTokenLength is the shortest worker token.
	MinBuilderTokenLength = 32
	// maxSocketPath is the longest Unix socket path Linux accepts (108 with the end mark), with room left.
	maxSocketPath = 100
)

// maxSubmissionsPerDay keeps a typing mistake from turning the limit off.
const maxSubmissionsPerDay = 1000

var defaultReservedPluginNames = []string{"admin", "api", "mndw", "plugins", "system"}

// Settings is everything the service needs to start.
type Settings struct {
	// Dev turns on the development settings. It is set by the --dev flag only.
	Dev bool
	// Listen is the address the web server binds, host:port.
	Listen string
	// BaseURL is the public address, scheme and host only. It is https unless Dev is set.
	BaseURL string
	// DataDir holds the database. Empty means a temporary folder, which only Dev allows.
	DataDir string
	// OutboxDir is where letters are written as .eml files. Only Dev allows it; empty in Dev means a folder
	// inside the data folder.
	OutboxDir string
	// MailFrom is the sender address of every letter.
	MailFrom string
	// MailProjectID is the mail provider's project that letters belong to. It is not a secret.
	MailProjectID string
	// MailAPIKey is the mail provider's key.
	MailAPIKey   Secret
	AdminTOTPKey Secret
	// BuilderToken is the worker token of the builder socket. Without it the socket is not opened and no build runs.
	// With --dev it is the fixed DevBuilderToken.
	BuilderToken Secret
	// JobsSocket is the path of the builder's Unix socket. Empty means no socket (and no token).
	JobsSocket string
	// JobsSocketGroup is the group that may open the socket (mode 0660); empty means the owner only (0600).
	JobsSocketGroup string
	// SignupOpen allows new account requests. Development mode turns it on by default.
	SignupOpen bool
	// ReservedPluginNames are names authors cannot register, including look-alike spellings: the built-in defaults
	// followed by the names of the config file.
	ReservedPluginNames []string
	// SubmissionsPerDay is how many versions one account may submit in 24 hours; zero means the service's default.
	SubmissionsPerDay int
}

// fileSettings is the config file. A pointer tells "not in the file" from a zero value.
type fileSettings struct {
	Listen              *string   `json:"listen"`
	BaseURL             *string   `json:"base_url"`
	DataDir             *string   `json:"data_dir"`
	OutboxDir           *string   `json:"outbox_dir"`
	MailFrom            *string   `json:"mail_from"`
	MailProjectID       *string   `json:"mail_project_id"`
	SignupOpen          *bool     `json:"signup_open"`
	ReservedPluginNames *[]string `json:"reserved_plugin_names"`
	JobsSocket          *string   `json:"jobs_socket"`
	JobsSocketGroup     *string   `json:"jobs_socket_group"`
	SubmissionsPerDay   *int      `json:"submissions_per_day"`
}

// newFlagSet builds the flag set for both Load and Usage.
func newFlagSet() *flag.FlagSet {
	fs := flag.NewFlagSet("mndw-authors", flag.ContinueOnError)

	fs.SetOutput(io.Discard)

	fs.Bool("dev", false, "development mode: temporary database, letters as files, plain http on a loopback address")
	fs.String("config", "", "path of the config file (JSON)")
	fs.String("secrets", "", "path of the secrets file (KEY=VALUE lines, mode 0600)")
	fs.String("listen", "", "address to listen on, host:port (default "+DefaultListen+")")
	fs.String("base-url", "", "public address, https://host (plain http only with --dev)")
	fs.String("data-dir", "", "folder of the database (required without --dev)")
	fs.String("outbox-dir", "", "folder for letters as .eml files (--dev only)")

	return fs
}

// Usage is the help text for --help.
func Usage() string {
	fs := newFlagSet()

	var out bytes.Buffer

	fs.SetOutput(&out)

	out.WriteString("Usage: mndw-authors [flags]\n\nFlags override the config file; secrets come from the secrets file only.\n\n")
	fs.PrintDefaults()
	out.WriteString("\nOperator commands: admin grant, admin revoke, admin reset-totp, account block, account unblock, account delete, account export, plugin free, job enqueue, job show.\n")

	return out.String()
}

// Load reads the settings from the command line arguments (without the program name) and the files they name.
// The error lists every problem it found and never contains a secret value.
func Load(args []string) (Settings, error) {
	fs := newFlagSet()

	if err := fs.Parse(args); err != nil {
		return Settings{}, err
	}

	if fs.NArg() > 0 {
		return Settings{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	flags := map[string]string{}

	fs.Visit(func(f *flag.Flag) {
		flags[f.Name] = f.Value.String()
	})

	s := Settings{
		Listen:              DefaultListen,
		ReservedPluginNames: append([]string(nil), defaultReservedPluginNames...),
	}
	signupInFile := false

	if path := flags["config"]; path != "" {
		var err error

		signupInFile, err = applyConfigFile(&s, path)
		if err != nil {
			return Settings{}, err
		}
	}

	if path := flags["secrets"]; path != "" {
		if err := applySecretsFile(&s, path); err != nil {
			return Settings{}, err
		}
	}

	s.Dev = flags["dev"] == "true"

	// Development opens sign-up unless the config file says otherwise; production keeps it closed until the file
	// opens it.
	if s.Dev && !signupInFile {
		s.SignupOpen = true
	}

	if v, ok := flags["listen"]; ok {
		s.Listen = v
	}

	if v, ok := flags["base-url"]; ok {
		s.BaseURL = v
	}

	if v, ok := flags["data-dir"]; ok {
		s.DataDir = v
	}

	if v, ok := flags["outbox-dir"]; ok {
		s.OutboxDir = v
	}

	if err := s.finish(); err != nil {
		return Settings{}, err
	}

	return s, nil
}

// applyConfigFile reads the config file into s and says whether the file set signup_open.
func applyConfigFile(s *Settings, path string) (bool, error) {
	data, _, err := readFile(path)
	if err != nil {
		return false, fmt.Errorf("config file: %w", err)
	}

	var f fileSettings

	if err := decodeStrict(data, &f); err != nil {
		return false, fmt.Errorf("config file %s: %w", path, err)
	}

	setString(&s.Listen, f.Listen)
	setString(&s.BaseURL, f.BaseURL)
	setString(&s.DataDir, f.DataDir)
	setString(&s.OutboxDir, f.OutboxDir)
	setString(&s.MailFrom, f.MailFrom)
	setString(&s.MailProjectID, f.MailProjectID)
	setString(&s.JobsSocket, f.JobsSocket)
	setString(&s.JobsSocketGroup, f.JobsSocketGroup)

	if f.SubmissionsPerDay != nil {
		if *f.SubmissionsPerDay < 1 || *f.SubmissionsPerDay > maxSubmissionsPerDay {
			return false, fmt.Errorf("config file %s: submissions_per_day: must be between 1 and %d (leave it out for the default)", path, maxSubmissionsPerDay)
		}

		s.SubmissionsPerDay = *f.SubmissionsPerDay
	}

	if f.ReservedPluginNames != nil {
		// Added to the defaults: a list of one private name must not unprotect "mndw" and "admin".
		s.ReservedPluginNames = append(s.ReservedPluginNames, (*f.ReservedPluginNames)...)
	}

	if f.SignupOpen == nil {
		return false, nil
	}

	s.SignupOpen = *f.SignupOpen

	return true, nil
}

func setString(dst *string, src *string) {
	if src != nil {
		*dst = *src
	}
}

// finish applies the defaults that depend on other settings, then checks everything and reports all problems.
func (s *Settings) finish() error {
	if s.Dev {
		if s.BaseURL == "" {
			s.BaseURL = "http://" + s.Listen
		}

		if s.MailFrom == "" {
			s.MailFrom = devMailFrom
		}
	}

	var problems []error

	add := func(format string, args ...any) {
		problems = append(problems, fmt.Errorf(format, args...))
	}

	if err := checkListen(s.Listen, s.Dev); err != nil {
		add("listen: %v", err)
	}

	base, err := normalizeBaseURL(s.BaseURL)

	switch {
	case err != nil:
		add("base_url: %v", err)
	case !s.Dev && !strings.HasPrefix(base, "https://"):
		add("base_url: %q is not https; plain http is a development setting and needs --dev", s.BaseURL)
	default:
		s.BaseURL = base
	}

	if s.MailFrom == "" {
		add("mail_from: required")
	} else if _, err := mail.ParseAddress(s.MailFrom); err != nil {
		add("mail_from: not an address")
	}

	if s.Dev {
		if s.MailProjectID != "" {
			add("mail_project_id: --dev writes letters to files and never sends mail; remove it from the config file")
		}

		if s.MailAPIKey.IsSet() {
			add("MAIL_API_KEY: --dev writes letters to files and never sends mail; remove it from the secrets file")
		}

		if s.AdminTOTPKey.IsSet() {
			add("ADMIN_TOTP_KEY: --dev uses its fixed test key; remove it from the secrets file")
		}

		if s.DataDir != "" {
			abs, err := filepath.Abs(s.DataDir)
			if err != nil {
				add("data_dir: %v", err)
			} else {
				s.DataDir = abs
			}
		}

		if s.OutboxDir != "" {
			abs, err := filepath.Abs(s.OutboxDir)
			if err != nil {
				add("outbox_dir: %v", err)
			} else {
				s.OutboxDir = abs
			}
		}
	} else {
		switch {
		case s.DataDir == "":
			add("data_dir: required without --dev (a temporary database is a development setting)")
		case !filepath.IsAbs(s.DataDir):
			add("data_dir: must be an absolute path")
		}

		if s.OutboxDir != "" {
			add("outbox_dir: letters as files are a development setting and need --dev")
		}

		s.checkMail(add)
	}

	s.checkJobs(add)

	if s.AdminTOTPKey.IsSet() {
		key, err := base64.StdEncoding.Strict().DecodeString(s.AdminTOTPKey.Reveal())
		if err != nil || len(key) != 32 {
			add("ADMIN_TOTP_KEY: must be base64 for 32 random bytes")
		}
	}

	return errors.Join(problems...)
}

// checkJobs judges the builder socket settings. The token and the socket belong together: one without the other is a
// mistake that would look like "no builder" at run time. A development run has the fixed token and a socket in its
// data folder (the caller picks the path when it is empty); it refuses a group and a token of its own.
func (s *Settings) checkJobs(add func(format string, args ...any)) {
	if s.Dev {
		if s.BuilderToken.IsSet() {
			add("BUILDER_TOKEN: --dev uses its fixed token; remove it from the secrets file")
		}

		if s.JobsSocketGroup != "" {
			add("jobs_socket_group: a group is a server setting and not for --dev")
		}

		s.BuilderToken = NewSecret(DevBuilderToken)

		if s.JobsSocket != "" && !filepath.IsAbs(s.JobsSocket) {
			add("jobs_socket: must be an absolute path")
		}

		return
	}

	if !s.BuilderToken.IsSet() {
		if s.JobsSocket != "" || s.JobsSocketGroup != "" {
			add("jobs_socket: the builder socket needs BUILDER_TOKEN in the secrets file")
		}

		return
	}

	if len(s.BuilderToken.Reveal()) < MinBuilderTokenLength {
		add("BUILDER_TOKEN: must be at least %d characters", MinBuilderTokenLength)
	}

	if s.BuilderToken.Reveal() == DevBuilderToken {
		add("BUILDER_TOKEN: this is the published development token; make a token of your own")
	}

	if s.JobsSocket == "" {
		s.JobsSocket = DefaultJobsSocket
	}

	if !filepath.IsAbs(s.JobsSocket) || len(s.JobsSocket) > maxSocketPath {
		add("jobs_socket: must be an absolute path of at most %d characters", maxSocketPath)
	}
}

// AdminTOTPKeyBytes returns the decoded AES key when configured.
func (s Settings) AdminTOTPKeyBytes() ([]byte, error) {
	if !s.AdminTOTPKey.IsSet() {
		return nil, nil
	}

	key, err := base64.StdEncoding.Strict().DecodeString(s.AdminTOTPKey.Reveal())
	if err != nil || len(key) != 32 {
		return nil, errors.New("ADMIN_TOTP_KEY: must be base64 for 32 random bytes")
	}

	return key, nil
}

// MailEnabled says whether letters go to the mail provider: the project id and the key are both set. Development
// mode never has it; its letters are files.
func (s *Settings) MailEnabled() bool {
	return !s.Dev && s.MailProjectID != "" && s.MailAPIKey.IsSet()
}

// checkMail judges the mail settings of a production start. None of them is allowed (no letters: sign-up stays
// closed and the reset page says it is not available); one without the other is a mistake that would look like
// "no letters" at run time, so it stops the start.
func (s *Settings) checkMail(add func(format string, args ...any)) {
	switch {
	case s.MailProjectID == "" && !s.MailAPIKey.IsSet():
		if s.SignupOpen {
			add("signup_open: needs mail: set mail_project_id in the config file and MAIL_API_KEY in the secrets file")
		}
	case s.MailProjectID == "":
		add("mail_project_id: required when MAIL_API_KEY is set")
	case !s.MailAPIKey.IsSet():
		add("MAIL_API_KEY: required in the secrets file when mail_project_id is set")
	case strings.TrimSpace(s.MailProjectID) != s.MailProjectID || strings.ContainsAny(s.MailProjectID, " \t\r\n"):
		add("mail_project_id: must not hold spaces")
	}
}

// checkListen requires host:port; in development the host must be a loopback address, because that mode
// accepts settings that are unsafe on a network.
func checkListen(addr string, dev bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("must be host:port")
	}

	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return errors.New("port must be a number from 0 to 65535")
	}

	if !dev {
		return nil
	}

	if host == "localhost" {
		return nil
	}

	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return errors.New("--dev listens on a loopback address only (127.0.0.1, ::1 or localhost)")
	}

	return nil
}

// normalizeBaseURL keeps scheme and host and drops a trailing slash.
func normalizeBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("required")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("not a valid address")
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("must start with https:// (or http:// with --dev)")
	}

	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be scheme and host only, such as https://example.org")
	}

	return u.Scheme + "://" + u.Host, nil
}

// readFile opens a file and returns its content and mode, reading from the opened file so the mode that was
// checked is the file that was read.
func readFile(path string) ([]byte, os.FileMode, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}

	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}

	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, 0, err
	}

	return data, info.Mode(), nil
}
