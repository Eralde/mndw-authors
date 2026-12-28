package accounts

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	totpPeriod = 30 * time.Second
	totpDigits = 6

	fixedDevTOTPSeed = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	devTOTPKey       = "mndw-authors-dev-key-32-bytes!!!"
)

func totpCode(secret []byte, step int64) string {
	var counter [8]byte

	binary.BigEndian.PutUint64(counter[:], uint64(step))

	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write(counter[:])
	hash := mac.Sum(nil)
	offset := hash[len(hash)-1] & 0x0f
	value := binary.BigEndian.Uint32(hash[offset:offset+4]) & 0x7fffffff

	return fmt.Sprintf("%06d", value%1_000_000)
}

func matchingTOTP(secret []byte, input string, now time.Time) (int64, bool) {
	code := normalizeCode(input)

	if len(code) != totpDigits {
		return 0, false
	}

	for _, digit := range code {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}

	current := now.Unix() / int64(totpPeriod.Seconds())
	matchedStep := int64(-1)
	matched := 0

	for step := current - 1; step <= current+1; step++ {
		if step < 0 {
			continue
		}

		candidate := totpCode(secret, step)
		equal := subtle.ConstantTimeCompare([]byte(code), []byte(candidate))
		matched |= equal

		if equal == 1 {
			matchedStep = step
		}
	}

	return matchedStep, matched == 1
}

func normalizeCode(input string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == '-' {
			return -1
		}

		return r
	}, strings.TrimSpace(input)))
}

func generateTOTPSecret(dev bool) ([]byte, string, error) {
	if dev {
		secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(fixedDevTOTPSeed)

		return secret, fixedDevTOTPSeed, err
	}

	secret := make([]byte, 20)

	if _, err := rand.Read(secret); err != nil {
		return nil, "", fmt.Errorf("make an authenticator secret: %w", err)
	}

	encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)

	return secret, encoded, nil
}

func groupedSecret(secret string) string {
	var groups []string

	for len(secret) > 4 {
		groups = append(groups, secret[:4])
		secret = secret[4:]
	}

	if secret != "" {
		groups = append(groups, secret)
	}

	return strings.Join(groups, " ")
}

func authenticatorURI(authorID, secret string) string {
	label := url.PathEscape("mndw-authors:" + authorID)
	query := url.Values{}

	query.Set("secret", secret)
	query.Set("issuer", "mndw-authors")
	query.Set("algorithm", "SHA1")
	query.Set("digits", strconv.Itoa(totpDigits))
	query.Set("period", strconv.Itoa(int(totpPeriod.Seconds())))

	return "otpauth://totp/" + label + "?" + query.Encode()
}

func newEnrollmentCode() (string, []byte, error) {
	value := make([]byte, 20)

	if _, err := rand.Read(value); err != nil {
		return "", nil, fmt.Errorf("make an enrollment code: %w", err)
	}

	plain := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(value)

	return groupedSecret(plain), hashEnrollmentCode(plain), nil
}

func hashEnrollmentCode(value string) []byte {
	return hashToken(normalizeCode(value))
}

func encryptTOTPSecret(key []byte, accountID int64, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("authenticator encryption key is not usable")
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("authenticator encryption is not available")
	}

	nonce := make([]byte, gcm.NonceSize())

	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("make an authenticator nonce: %w", err)
	}

	return append(nonce, gcm.Seal(nil, nonce, plain, fmt.Appendf(nil, "mndw-authors-totp-v1:%d", accountID))...), nil
}

func decryptTOTPSecret(key []byte, accountID int64, sealed []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("authenticator encryption key is not usable")
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil || len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("stored authenticator secret cannot be read")
	}

	plain, err := gcm.Open(
		nil,
		sealed[:gcm.NonceSize()],
		sealed[gcm.NonceSize():],
		fmt.Appendf(nil, "mndw-authors-totp-v1:%d", accountID),
	)
	if err != nil {
		return nil, errors.New("stored authenticator secret cannot be read")
	}

	return plain, nil
}
