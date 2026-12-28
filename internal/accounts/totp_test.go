package accounts

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

func TestRFC6238SHA1VectorsSixDigits(t *testing.T) {
	secret := []byte("12345678901234567890")
	cases := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1_111_111_109, "081804"},
		{1_111_111_111, "050471"},
		{1_234_567_890, "005924"},
		{2_000_000_000, "279037"},
		{20_000_000_000, "353130"},
	}

	for _, tc := range cases {
		if got := totpCode(secret, tc.unix/30); got != tc.want {
			t.Errorf("TOTP at %d: want %s, got %s", tc.unix, tc.want, got)
		}
	}
}

func TestTOTPWindowAndInputSpaces(t *testing.T) {
	secret := []byte("test-secret-for-six-digits")
	now := time.Unix(300*30+7, 0)

	for _, step := range []int64{299, 300, 301} {
		input := totpCode(secret, step)

		if step == 300 {
			input = input[:3] + " " + input[3:]
		}

		if got, ok := matchingTOTP(secret, input, now); !ok || got != step {
			t.Errorf("step %d was not accepted: got %d, accepted %t", step, got, ok)
		}
	}

	for _, step := range []int64{298, 302} {
		if _, ok := matchingTOTP(secret, totpCode(secret, step), now); ok {
			t.Errorf("step %d outside the accepted window was accepted", step)
		}
	}

	for _, input := range []string{"", "12345", "1234567", "12x456", "１２３４５６"} {
		if _, ok := matchingTOTP(secret, input, now); ok {
			t.Errorf("invalid code %q was accepted", input)
		}
	}
}

func TestAuthenticatorSecretEncryption(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	secret := []byte("twenty-byte-totp-seed")
	const accountID = 42

	sealed, err := encryptTOTPSecret(key, accountID, secret)
	if err != nil {
		t.Fatal(err)
	}

	opened, err := decryptTOTPSecret(key, accountID, sealed)
	if err != nil || !bytes.Equal(opened, secret) {
		t.Fatalf("decrypted seed differs: %q, %v", opened, err)
	}

	sealed[len(sealed)-1] ^= 1

	if _, err = decryptTOTPSecret(key, accountID, sealed); err == nil {
		t.Fatal("tampering with an encrypted seed must fail")
	}
}

func TestAuthenticatorSecretCannotMoveBetweenAccounts(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	secret := []byte("twenty-byte-totp-seed")

	sealed, err := encryptTOTPSecret(key, 42, secret)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = decryptTOTPSecret(key, 43, sealed); err == nil {
		t.Fatal("an encrypted seed moved to another account must not open")
	}
}

func TestAuthenticatorSecretSealedWithoutAccountBindingIsRejected(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}

	nonce := make([]byte, gcm.NonceSize())
	legacy := append(nonce, gcm.Seal(nil, nonce, []byte("legacy seed"), []byte("mndw-authors-totp-v1"))...)

	if _, err = decryptTOTPSecret(key, 42, legacy); err == nil {
		t.Fatal("a seed sealed without its account id must not open")
	}
}

func TestDevAuthenticatorSeedIsFixed(t *testing.T) {
	secret, encoded, err := generateTOTPSecret(true)
	if err != nil {
		t.Fatal(err)
	}

	want, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(fixedDevTOTPSeed)
	if err != nil || encoded != fixedDevTOTPSeed || !bytes.Equal(secret, want) {
		t.Fatalf("development seed is not the fixed seed: %q, %v", encoded, err)
	}
}

func TestEnrollmentCodeSpacesDoNotChangeItsHash(t *testing.T) {
	code, hash, err := newEnrollmentCode()
	if err != nil {
		t.Fatal(err)
	}

	if subtle.ConstantTimeCompare(hash, hashEnrollmentCode(code)) != 1 {
		t.Fatal("the displayed enrollment code did not match its stored hash")
	}

	if subtle.ConstantTimeCompare(hash, hashEnrollmentCode(strings.ToLower(code))) != 1 {
		t.Fatal("lowercase enrollment code must match the displayed code")
	}
}
