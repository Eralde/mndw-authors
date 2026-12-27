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

// action is what a request asks for; the rules of an action are counted together.
type action int

const (
	actionSignup action = iota + 1
	actionLogin
	actionCreate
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
	name   string
	action action
	by     keyKind
	limit  int
	window time.Duration
	// message is the text key of the refusal page.
	message string
	// ignoreTag cuts "+tag" from the local part of the address in the key, so that "a+1@" and "a+2@" count as one
	// mailbox. Only the sign-up rules do it: at login it would let one person lock another out.
	ignoreTag bool
	// clearedByLogin means that a right password deletes the counter instead of taking back one attempt.
	clearedByLogin bool
}

const (
	hour = time.Hour
	day  = 24 * time.Hour
)

// rules is the one table of limits. A request counts against every rule of its action and is refused when any of
// them is full; nothing is counted then. Two windows on one key (an hour and a day) are two rules: the short one
// stops a burst, the long one a slow stream.
//
// What the rules do not limit: right passwords. A right password takes its own count back, so a client that holds an
// account can sign in as often as the hash slots allow, and while it does so other people may get the "busy" page.
// The rules bound guesses, not the work of a person who knows the password.
//
//   - signup by address: a stranger cannot fill somebody's mailbox with letters. The "+tag" of the local part is cut
//     ("a+1@" and "a+2@" are one mailbox, only here); dots and other spellings are not folded, the client and service
//     rules bound those.
//   - signup by client: one machine or network cannot flood many mailboxes.
//   - signup by service: a botnet cannot make the service the source of a flood; it also bounds the mail bill.
//   - login by pair: one client guesses at most 10 passwords for one address per 15 minutes. A right password
//     deletes the counter.
//   - login by client: one client cannot try many addresses with wrong passwords.
//   - login by address: guesses from many clients at one address stay under 100 a day. The same limit locks the
//     owner out for as long, also with the right password.
//   - create by client: one client cannot make many accounts through links it holds (every creation costs a hash).
var rules = []rule{
	{name: "signup-address-hour", action: actionSignup, by: byAddress, limit: 3, window: hour, message: "limit.signup_address", ignoreTag: true},
	{name: "signup-address-day", action: actionSignup, by: byAddress, limit: 6, window: day, message: "limit.signup_address", ignoreTag: true},
	{name: "signup-client-hour", action: actionSignup, by: byClient, limit: 10, window: hour, message: "limit.signup_busy"},
	{name: "signup-client-day", action: actionSignup, by: byClient, limit: 30, window: day, message: "limit.signup_busy"},
	{name: "signup-service-day", action: actionSignup, by: byService, limit: 200, window: day, message: "limit.signup_busy"},
	{name: "login-pair", action: actionLogin, by: byPair, limit: 10, window: 15 * time.Minute, message: "limit.login", clearedByLogin: true},
	{name: "login-client", action: actionLogin, by: byClient, limit: 50, window: 15 * time.Minute, message: "limit.login"},
	{name: "login-address", action: actionLogin, by: byAddress, limit: 100, window: day, message: "limit.login"},
	{name: "create-client", action: actionCreate, by: byClient, limit: 30, window: hour, message: "limit.create"},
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
		if r.action != a {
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

		if !current.logged {
			toLog = append(toLog, current.rule.name)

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
		s.log.Warn("request limit reached", "rule", name)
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

		if rightPassword && h.rule.clearedByLogin {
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
