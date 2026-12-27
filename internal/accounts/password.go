package accounts

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	saltLength = 16
	keyLength  = 32
)

// errUnreadableHash means a stored hash is not in the form hash writes or has parameters that are refused.
var errUnreadableHash = errors.New("stored password hash cannot be read")

// errHashBusy means all hash slots stayed taken for the whole wait: the request is answered with 503.
var errHashBusy = errors.New("password hashing is busy")

// PasswordConfig sets the Argon2id cost and how many hashes may run at once. A zero field takes its default. The
// defaults hold the production values: 64 MiB, 3 passes, one lane, and two hashes at a time (at most 128 MiB of
// hash memory at once, whatever the number of requests).
type PasswordConfig struct {
	MemoryKiB     uint32
	Iterations    uint32
	Parallelism   uint8
	MaxConcurrent int
	WaitTimeout   time.Duration
}

type passwordHasher struct {
	params PasswordConfig
	slots  chan struct{}
}

func defaultPasswordConfig() PasswordConfig {
	return PasswordConfig{
		MemoryKiB:     64 * 1024,
		Iterations:    3,
		Parallelism:   1,
		MaxConcurrent: 2,
		WaitTimeout:   3 * time.Second,
	}
}

func newPasswordHasher(params PasswordConfig) (*passwordHasher, error) {
	defaults := defaultPasswordConfig()

	if params.MemoryKiB == 0 {
		params.MemoryKiB = defaults.MemoryKiB
	}

	if params.Iterations == 0 {
		params.Iterations = defaults.Iterations
	}

	if params.Parallelism == 0 {
		params.Parallelism = defaults.Parallelism
	}

	if params.MaxConcurrent == 0 {
		params.MaxConcurrent = defaults.MaxConcurrent
	}

	if params.WaitTimeout == 0 {
		params.WaitTimeout = defaults.WaitTimeout
	}

	if params.MemoryKiB < 8*uint32(params.Parallelism) || params.Iterations < 1 || params.MaxConcurrent < 1 || params.WaitTimeout < 0 {
		return nil, errors.New("invalid password hash parameters")
	}

	return &passwordHasher{params: params, slots: make(chan struct{}, params.MaxConcurrent)}, nil
}

func (h *passwordHasher) hash(ctx context.Context, password string) (string, error) {
	if err := h.acquire(ctx); err != nil {
		return "", err
	}

	defer h.release()

	salt := make([]byte, saltLength)

	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("make password salt: %w", err)
	}

	key := argon2.IDKey([]byte(password), salt, h.params.Iterations, h.params.MemoryKiB, h.params.Parallelism, keyLength)

	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		h.params.MemoryKiB,
		h.params.Iterations,
		h.params.Parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

func (h *passwordHasher) verify(ctx context.Context, encoded, password string) (bool, bool, error) {
	stored, err := parsePasswordHash(encoded)
	if err != nil {
		return false, false, err
	}

	if err := h.acquire(ctx); err != nil {
		return false, false, err
	}

	defer h.release()

	key := argon2.IDKey([]byte(password), stored.salt, stored.iterations, stored.memory, stored.parallelism, uint32(len(stored.key)))
	matches := subtle.ConstantTimeCompare(key, stored.key) == 1
	needsRehash := stored.memory != h.params.MemoryKiB || stored.iterations != h.params.Iterations || stored.parallelism != h.params.Parallelism ||
		len(stored.salt) != saltLength || len(stored.key) != keyLength

	return matches, needsRehash, nil
}

func (h *passwordHasher) acquire(ctx context.Context) error {
	timer := time.NewTimer(h.params.WaitTimeout)

	defer timer.Stop()

	select {
	case h.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return errHashBusy
	case <-timer.C:
		return errHashBusy
	}
}

func (h *passwordHasher) release() {
	<-h.slots
}

type parsedPasswordHash struct {
	memory      uint32
	iterations  uint32
	parallelism uint8
	salt        []byte
	key         []byte
}

// parsePasswordHash reads the one form that hash writes: "$argon2id$v=19$m=<KiB>,t=<passes>,p=<lanes>$<salt>$<key>".
// The parameters must be in that order and written the way hash writes them. Values that would make a login cost
// more than a hash does today, or that argon2 cannot run, are refused.
func parsePasswordHash(encoded string) (parsedPasswordHash, error) {
	parts := strings.Split(encoded, "$")

	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v=19" {
		return parsedPasswordHash{}, errUnreadableHash
	}

	var memory, iterations, lanes uint32

	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &lanes); err != nil ||
		fmt.Sprintf("m=%d,t=%d,p=%d", memory, iterations, lanes) != parts[3] {
		return parsedPasswordHash{}, errUnreadableHash
	}

	if iterations < 1 || iterations > 10 || lanes < 1 || lanes > 8 || memory < 8*lanes || memory > 256*1024 {
		return parsedPasswordHash{}, errUnreadableHash
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return parsedPasswordHash{}, errUnreadableHash
	}

	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) < 16 || len(key) > 64 {
		return parsedPasswordHash{}, errUnreadableHash
	}

	return parsedPasswordHash{
		memory:      memory,
		iterations:  iterations,
		parallelism: uint8(lanes),
		salt:        salt,
		key:         key,
	}, nil
}
