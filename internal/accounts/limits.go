package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// action is what a request asks for; the rules of an action are counted together. The values are bits, so that one
// rule can count several actions (the letters of the whole service).
type action int

const (
	actionSignup action = 1 << iota
	actionLogin
	actionCreate
	actionReset
	actionSetPassword
	actionChange
	actionTOTP
	// actionResetLetter is counted when a reset letter is really sent, after the answer.
	actionResetLetter
)

// keyKind says what a rule counts by.
type keyKind int

const (
	// byAddress is the e-mail address in the form accounts are compared by.
	byAddress keyKind = iota + 1
	// byClient is the client address (web.ClientIP).
	byClient
	// byPair is the address and the client address together.
	byPair
	// byService is one counter for the whole service.
	byService
)

// rule limits one action by one key in a fixed window. The window starts with the first counted attempt.
type rule struct {
	// name is what the log shows, and the first half of the key of the row.
	name string
	// actions are the requests that count against the rule.
	actions action
	by      keyKind
	limit   int
	window  time.Duration
	// message is the text key of the refusal page; a rule that is counted after the answer has none.
	message string
	// ignoreTag cuts "+tag" from the local part of the address in the key, so that "a+1@" and "a+2@" count as one
	// mailbox. Only the sign-up rules do it: at login it would let one person lock another out.
	ignoreTag bool
	// clearedByRightPassword means that a right password deletes the counter instead of taking back one attempt.
	clearedByRightPassword bool
}

const (
	hour = time.Hour
	day  = 24 * time.Hour
)

// rules is the one table of limits. A request counts against every rule of its action and is refused when any of
// them is full; nothing is counted then. Two windows on one key (an hour and a day) are two rules: the short one
// stops a burst, the long one a slow stream.
//
// What the rules do not limit: right passwords. A right password takes its own count back (a sign-in, and the current
// password of a password change), so a client that holds an account can sign in or change its password as often as the
// hash slots allow, and while it does so other people may get the "busy" page. The rules bound guesses, not the work of
// a person who knows the password. Notice letters ("password changed") are in no rule either.
//
//   - signup by address: a stranger cannot fill somebody's mailbox with letters. The "+tag" of the local part is cut
//     ("a+1@" and "a+2@" are one mailbox, only here); dots and other spellings are not folded, the client and service
//     rules bound those.
//   - signup by client: one machine or network cannot flood many mailboxes.
//   - sign-up letters of the whole service: a botnet cannot make the service the source of a flood. It counts
//     requests, so made-up addresses use it up too; the reset letters have a counter of their own and are not
//     reached by it.
//   - reset letters of the whole service: counts the letters that are really handed to the sender, after the answer
//     and only for addresses that have an account, so made-up addresses cost nothing here. When it is full the
//     letter is not sent and the log names the rule; the person sees the same page as always. Together with the
//     sign-up letters this bounds the mail bill (200 and 100 a day).
//   - login by pair: one client guesses at most 10 passwords for one address per 15 minutes. A right password
//     deletes the counter.
//   - login by client: one client cannot try many addresses with wrong passwords.
//   - login by address: guesses from many clients at one address stay under 100 a day. The same limit locks the
//     owner out for as long, also with the right password; a reset clears these counters.
//   - create by client: one client cannot make many accounts through links it holds (every creation costs a hash).
//   - reset by address and by client: the same as sign-up, for the letters that a reset sends. A reset for an
//     address that no account uses sends nothing but counts the same, so the limit tells nothing about accounts.
//     The address is counted by its spelling, with no hour-to-day stream: the window must not be longer than the
//     life of the link (one hour), so that a person who is refused has a live link from an earlier request
//     in the mailbox, if those letters went out (with a mail provider that fails they did not, and the person
//     waits out the hour: the count is not given back, because only known addresses would get it back and that would
//     show which addresses have an account); a longer window would let a stranger lock the owner out of the reset for a day.
//   - set a password behind a reset link, by client: one client cannot keep the hash slots busy through a link.
//   - change by address (the account's own) and by client: someone who holds a stolen session cannot guess the
//     current password.
var rules = []rule{
	{name: "signup-address-hour", actions: actionSignup, by: byAddress, limit: 3, window: hour, message: "limit.signup_address", ignoreTag: true},
	{name: "signup-address-day", actions: actionSignup, by: byAddress, limit: 6, window: day, message: "limit.signup_address", ignoreTag: true},
	{name: "signup-client-hour", actions: actionSignup, by: byClient, limit: 10, window: hour, message: "limit.signup_busy"},
	{name: "signup-client-day", actions: actionSignup, by: byClient, limit: 30, window: day, message: "limit.signup_busy"},
	{name: "signup-service-day", actions: actionSignup, by: byService, limit: 200, window: day, message: "limit.letters_busy"},
	{name: "reset-letters-service-day", actions: actionResetLetter, by: byService, limit: 100, window: day},
	{name: "login-pair", actions: actionLogin, by: byPair, limit: 10, window: 15 * time.Minute, message: "limit.login", clearedByRightPassword: true},
	{name: "login-client", actions: actionLogin, by: byClient, limit: 50, window: 15 * time.Minute, message: "limit.login"},
	{name: "login-address", actions: actionLogin, by: byAddress, limit: 100, window: day, message: "limit.login"},
	{name: "create-client", actions: actionCreate, by: byClient, limit: 30, window: hour, message: "limit.create"},
	{name: "reset-address-hour", actions: actionReset, by: byAddress, limit: 3, window: hour, message: "limit.reset_address"},
	{name: "reset-client-hour", actions: actionReset, by: byClient, limit: 10, window: hour, message: "limit.reset_busy"},
	{name: "reset-client-day", actions: actionReset, by: byClient, limit: 30, window: day, message: "limit.reset_busy"},
	{name: "set-password-client", actions: actionSetPassword, by: byClient, limit: 30, window: hour, message: "limit.set_password"},
	{name: "change-account", actions: actionChange, by: byAddress, limit: 10, window: 15 * time.Minute, message: "limit.change", clearedByRightPassword: true},
	{name: "change-client", actions: actionChange, by: byClient, limit: 50, window: 15 * time.Minute, message: "limit.change"},
	{name: "totp-account-day", actions: actionTOTP, by: byAddress, limit: 10, window: day, message: "limit.totp"},
	{name: "totp-client", actions: actionTOTP, by: byClient, limit: 50, window: 15 * time.Minute, message: "limit.totp"},
}

var accountlessLimitRules = map[string]string{
	"signup-client-hour":        "the counter is shared by every account using this client",
	"signup-client-day":         "the counter is shared by every account using this client",
	"signup-service-day":        "the counter is shared by the whole service",
	"reset-letters-service-day": "the counter is shared by the whole service",
	"login-client":              "the counter is shared by every account using this client",
	"create-client":             "the counter is shared by every account using this client",
	"reset-client-hour":         "the counter is shared by every account using this client",
	"reset-client-day":          "the counter is shared by every account using this client",
	"set-password-client":       "the counter is shared by every account using this client",
	"change-client":             "the counter is shared by every account using this client",
	"totp-client":               "the counter is shared by every account using this client",
}

type accountLimitScope struct {
	rule       string
	key        string
	pairSuffix bool
}

func limitScopesForAccount(emailKey string, all []rule) ([]accountLimitScope, error) {
	scopes := make([]accountLimitScope, 0)
	seenUnscoped := make(map[string]bool)

	for _, current := range all {
		switch current.by {
		case byAddress:
			if emailKey == "" {
				continue
			}

			key := emailKey

			if current.ignoreTag {
				key = withoutTag(key)
			}

			scopes = append(scopes, accountLimitScope{rule: current.name, key: key})
		case byPair:
			if emailKey == "" {
				continue
			}

			scopes = append(scopes, accountLimitScope{rule: current.name, key: emailKey, pairSuffix: true})
		case byClient, byService:
			if accountlessLimitRules[current.name] == "" {
				return nil, fmt.Errorf("limit rule %q has no account scope or holds-none reason", current.name)
			}

			seenUnscoped[current.name] = true
		default:
			return nil, fmt.Errorf("limit rule %q has an unknown key kind", current.name)
		}
	}

	for name := range accountlessLimitRules {
		if !seenUnscoped[name] {
			return nil, fmt.Errorf("holds-none limit rule %q is missing from the rule table", name)
		}
	}

	return scopes, nil
}

func accountLimitPredicate(emailKey string, all []rule) (string, []any, error) {
	scopes, err := limitScopesForAccount(emailKey, all)
	if err != nil {
		return "", nil, err
	}

	if len(scopes) == 0 {
		return "0", nil, nil
	}

	conditions := make([]string, 0, len(scopes))
	args := make([]any, 0, len(scopes)*2)

	for _, scope := range scopes {
		if scope.pairSuffix {
			conditions = append(conditions, "(rule = ? AND instr(key, '|') > 0 AND substr(key, instr(key, '|') + 1) = ?)")
		} else {
			conditions = append(conditions, "(rule = ? AND key = ?)")
		}

		args = append(args, scope.rule, scope.key)
	}

	return "(" + strings.Join(conditions, " OR ") + ")", args, nil
}

// held is a counted attempt, so that it can be taken back.
type held struct {
	rule      rule
	key       string
	windowEnd int64
}

// refusal is the answer to a request that a rule stopped.
type refusal struct {
	message string
	wait    time.Duration
}

// key returns the key of the row for this request, or false when the request has none for the rule (an address that
// is not valid cannot be counted by address).
func (r rule) key(emailKey, client string) (string, bool) {
	switch r.by {
	case byAddress:
		if r.ignoreTag {
			return withoutTag(emailKey), emailKey != ""
		}

		return emailKey, emailKey != ""
	case byClient:
		return client, true
	case byPair:
		// The client address has no "|", so the pair cannot be read two ways.
		return client + "|" + emailKey, emailKey != ""
	default:
		return "-", true
	}
}

// count checks the rules of an action and counts the request, in one database step: the transaction takes the write
// lock when it begins, so parallel requests cannot all pass a limit that has one place left. A request that any rule
// stops changes no counter (it costs nothing and does not make a window longer); the first refusal of a rule in a
// window is written to the log, by rule name only. emailKey is empty when the request has no valid address.
func (s *Service) count(ctx context.Context, a action, emailKey, client string) ([]held, *refusal, error) {
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin the limit check: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	now := s.clock.Now()
	stored := toStored(now)
	var accountID int64

	if emailKey != "" {
		err = tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE email_key = ?", emailKey).Scan(&accountID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("look up account for a limit: %w", err)
		}
	}

	if _, err = tx.ExecContext(ctx, "DELETE FROM request_limits WHERE window_ends_at <= ?", stored); err != nil {
		return nil, nil, fmt.Errorf("remove expired counters: %w", err)
	}

	type row struct {
		held
		count  int
		logged bool
	}

	var rows []row

	for _, r := range rules {
		if r.actions&a == 0 {
			continue
		}

		key, ok := r.key(emailKey, client)

		if !ok {
			continue
		}

		current := row{held: held{rule: r, key: key, windowEnd: toStored(now.Add(r.window))}}

		var logged int

		err = tx.QueryRowContext(
			ctx,
			"SELECT count, window_ends_at, logged FROM request_limits WHERE rule = ? AND key = ?",
			r.name,
			key,
		).Scan(&current.count, &current.windowEnd, &logged)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("read a counter: %w", err)
		}

		current.logged = logged == 1
		rows = append(rows, current)
	}

	var stopped *refusal

	var toLog []string

	for _, current := range rows {
		if current.count < current.rule.limit {
			continue
		}

		wait := fromStored(current.windowEnd).Sub(now)

		if stopped == nil || wait > stopped.wait {
			stopped = &refusal{message: current.rule.message, wait: wait}
		}

		if !current.logged || a&actionTOTP != 0 {
			toLog = append(toLog, current.rule.name)

			if !current.logged {
				_, err = tx.ExecContext(
					ctx,
					"UPDATE request_limits SET logged = 1 WHERE rule = ? AND key = ?",
					current.rule.name,
					current.key,
				)
				if err != nil {
					return nil, nil, fmt.Errorf("mark a refusal as logged: %w", err)
				}
			}
		}
	}

	if stopped == nil {
		for _, current := range rows {
			_, err = tx.ExecContext(
				ctx,
				`INSERT INTO request_limits (rule, key, count, window_ends_at) VALUES (?, ?, 1, ?)
				ON CONFLICT (rule, key) DO UPDATE SET count = count + 1`,
				current.rule.name,
				current.key,
				current.windowEnd,
			)
			if err != nil {
				return nil, nil, fmt.Errorf("count an attempt: %w", err)
			}
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("finish the limit check: %w", err)
	}

	for _, name := range toLog {
		s.log.Warn("request limit reached", "account", accountID, "rule", name)
	}

	if stopped != nil {
		return nil, stopped, nil
	}

	counted := make([]held, len(rows))

	for i, current := range rows {
		counted[i] = current.held
	}

	return counted, nil, nil
}

// deleteExpiredLimits removes counters whose window has ended. It runs at start; every counted request does the same
// inside its own step.
func (s *Service) deleteExpiredLimits(ctx context.Context) error {
	_, err := s.db.DB().ExecContext(ctx, "DELETE FROM request_limits WHERE window_ends_at <= ?", toStored(s.clock.Now()))
	if err != nil {
		return fmt.Errorf("remove expired counters: %w", err)
	}

	return nil
}

// giveBack takes counted attempts back: for a request that did not do the work the limit protects (the letter was
// not sent, no hash was made). With rightPassword the counters that a right login clears are deleted, and the
// others lose this one attempt, so the failures of other people stay counted. A counter whose window has ended is
// left alone: the attempt is not in the new window.
func (s *Service) giveBack(ctx context.Context, counted []held, rightPassword bool) {
	// The request may be over by now (the client went away); the counters must be right anyway.
	ctx = context.WithoutCancel(ctx)

	for _, h := range counted {
		var err error

		if rightPassword && h.rule.clearedByRightPassword {
			_, err = s.db.DB().ExecContext(ctx, "DELETE FROM request_limits WHERE rule = ? AND key = ?", h.rule.name, h.key)
		} else {
			_, err = s.db.DB().ExecContext(
				ctx,
				"UPDATE request_limits SET count = count - 1 WHERE rule = ? AND key = ? AND window_ends_at = ? AND count > 0",
				h.rule.name,
				h.key,
				h.windowEnd,
			)

			// A counter with nothing in it holds only a key (an address) until its window ends, and a client that
			// makes requests it cancels would otherwise fill the table: it goes now.
			if err == nil {
				_, err = s.db.DB().ExecContext(
					ctx,
					"DELETE FROM request_limits WHERE rule = ? AND key = ? AND window_ends_at = ? AND count = 0",
					h.rule.name,
					h.key,
					h.windowEnd,
				)
			}
		}

		if err != nil {
			s.log.Error("take back a counted attempt", "rule", h.rule.name, "err", err)
		}
	}
}

// withoutTag returns the key of an address without the "+tag" of its local part ("a+x@b.org" is "a@b.org"). A "+" at
// the start is part of the name and stays.
func withoutTag(emailKey string) string {
	at := strings.LastIndexByte(emailKey, '@')

	if at < 0 {
		return emailKey
	}

	if plus := strings.IndexByte(emailKey[:at], '+'); plus > 0 {
		return emailKey[:plus] + emailKey[at:]
	}

	return emailKey
}

// waitKey is the text key of the time to wait, rounded up to a phrase that is never earlier than the real time and
// needs no plural forms in any language.
func waitKey(wait time.Duration) string {
	switch {
	case wait <= 5*time.Minute:
		return "limit.wait.minutes"
	case wait <= 30*time.Minute:
		return "limit.wait.half_hour"
	case wait <= time.Hour:
		return "limit.wait.hour"
	case wait <= 3*time.Hour:
		return "limit.wait.hours_few"
	case wait <= 12*time.Hour:
		return "limit.wait.hours_many"
	default:
		return "limit.wait.day"
	}
}

// retryAfter writes the Retry-After header, in whole seconds, rounded up.
func (f *refusal) retryAfter(w http.ResponseWriter) {
	seconds := int64((f.wait + time.Second - 1) / time.Second)

	w.Header().Set("Retry-After", strconv.FormatInt(max(seconds, 1), 10))
}
