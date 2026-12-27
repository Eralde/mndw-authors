package accounts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProductionPasswordCost(t *testing.T) {
	c := defaultPasswordConfig()

	if c.MemoryKiB != 64*1024 || c.Iterations != 3 || c.Parallelism != 1 {
		t.Errorf("the production cost is argon2id m=64 MiB, t=3, p=1: %+v", c)
	}

	if c.MaxConcurrent < 1 || c.MaxConcurrent > 4 {
		t.Errorf("only a few hashes may run at once, have %d", c.MaxConcurrent)
	}
}

func TestPasswordHashIsArgon2idWithItsParametersAndASaltOfItsOwn(t *testing.T) {
	h, err := newPasswordHasher(PasswordConfig{MemoryKiB: 16, Iterations: 2, Parallelism: 1})
	if err != nil {
		t.Fatal(err)
	}

	first, err := h.hash(context.Background(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	second, err := h.hash(context.Background(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(first, "$argon2id$v=19$m=16,t=2,p=1$") || strings.Contains(first, goodPassword) {
		t.Errorf("the parameters belong in the stored string: %q", first)
	}

	if first == second {
		t.Error("two hashes of one password must differ: the salt is random")
	}

	ok, outdated, err := h.verify(context.Background(), first, goodPassword)
	if err != nil || !ok || outdated {
		t.Errorf("the right password must verify with current parameters: %t %t %v", ok, outdated, err)
	}

	if ok, _, _ := h.verify(context.Background(), first, goodPassword+"x"); ok {
		t.Error("a wrong password must not verify")
	}

	stronger, _ := newPasswordHasher(PasswordConfig{MemoryKiB: 32, Iterations: 2, Parallelism: 1})

	if ok, outdated, _ := stronger.verify(context.Background(), first, goodPassword); !ok || !outdated {
		t.Errorf("a hash made with other parameters must still verify and be marked outdated: %t %t", ok, outdated)
	}
}

func TestAStoredHashThatIsNotUsableIsRefusedForItsOwnReason(t *testing.T) {
	h, _ := newPasswordHasher(cheapPasswords())

	const salt = "c2FsdHNhbHQ"
	const key = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

	good := "$argon2id$v=19$m=8,t=1,p=1$" + salt + "$" + key

	if ok, _, err := h.verify(context.Background(), good, goodPassword); err != nil || ok {
		t.Fatalf("the control row must be readable (and not match): %t %v", ok, err)
	}

	for name, stored := range map[string]string{
		"empty":                 "",
		"plain text":            "plain",
		"another variant":       "$argon2i$v=19$m=8,t=1,p=1$" + salt + "$" + key,
		"another version":       "$argon2id$v=16$m=8,t=1,p=1$" + salt + "$" + key,
		"memory over the cap":   "$argon2id$v=19$m=262145,t=1,p=1$" + salt + "$" + key,
		"memory under the lane": "$argon2id$v=19$m=7,t=1,p=1$" + salt + "$" + key,
		"no passes":             "$argon2id$v=19$m=8,t=0,p=1$" + salt + "$" + key,
		"too many passes":       "$argon2id$v=19$m=8,t=11,p=1$" + salt + "$" + key,
		"no lanes":              "$argon2id$v=19$m=8,t=1,p=0$" + salt + "$" + key,
		"too many lanes":        "$argon2id$v=19$m=72,t=1,p=9$" + salt + "$" + key,
		"parameters swapped":    "$argon2id$v=19$t=1,m=8,p=1$" + salt + "$" + key,
		"a parameter twice":     "$argon2id$v=19$m=8,m=8,p=1$" + salt + "$" + key,
		"a leading zero":        "$argon2id$v=19$m=08,t=1,p=1$" + salt + "$" + key,
		"salt of 7 bytes":       "$argon2id$v=19$m=8,t=1,p=1$c2FsdHNhbA$" + key,
		"key of 15 bytes":       "$argon2id$v=19$m=8,t=1,p=1$" + salt + "$a2V5a2V5a2V5a2V5a2V5",
		"key not base64":        "$argon2id$v=19$m=8,t=1,p=1$" + salt + "$!!",
	} {
		t.Run(name, func(t *testing.T) {
			ok, _, err := h.verify(context.Background(), stored, goodPassword)

			if ok || !errors.Is(err, errUnreadableHash) {
				t.Errorf("verify = %t, %v; want a refusal that says the hash cannot be read", ok, err)
			}
		})
	}
}

func TestOnlyAFewHashesRunAtOnce(t *testing.T) {
	params := cheapPasswords()
	params.MaxConcurrent = 2
	params.WaitTimeout = 5 * time.Millisecond

	h, err := newPasswordHasher(params)
	if err != nil {
		t.Fatal(err)
	}

	h.slots <- struct{}{}
	h.slots <- struct{}{}

	if _, err := h.hash(context.Background(), goodPassword); !errors.Is(err, errHashBusy) {
		t.Errorf("with every slot taken a hash must give up after the wait: %v", err)
	}

	<-h.slots

	if _, err := h.hash(context.Background(), goodPassword); err != nil {
		t.Errorf("a free slot must be used: %v", err)
	}
}
