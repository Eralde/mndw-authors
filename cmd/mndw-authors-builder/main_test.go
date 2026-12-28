package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/config"
)

func TestDevUsesTheFixedTokenAndRefusesAFile(t *testing.T) {
	token, err := loadToken(true, "")
	if err != nil || token.Reveal() != config.DevBuilderToken {
		t.Fatalf("dev token: %v %v", token, err)
	}

	if _, err = loadToken(true, "/some/file"); err == nil {
		t.Fatal("--dev with a secrets file was accepted")
	}

	if _, err = loadToken(false, ""); err == nil {
		t.Fatal("no --dev and no secrets file was accepted")
	}
}

func TestTokenFileHoldsTheTokenAndNothingElse(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string, mode os.FileMode) string {
		path := filepath.Join(dir, name)

		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}

		return path
	}

	good := strings.Repeat("t", 40)

	if token, err := loadToken(false, write("ok", "BUILDER_TOKEN="+good+"\n", 0o600)); err != nil || token.Reveal() != good {
		t.Fatalf("good file: %v", err)
	}

	for name, path := range map[string]string{
		"open to others":                  write("open", "BUILDER_TOKEN="+good+"\n", 0o644),
		"other secret":                    write("more", "BUILDER_TOKEN="+good+"\nMAIL_API_KEY=abc\n", 0o600),
		"short token":                     write("short", "BUILDER_TOKEN=abc\n", 0o600),
		"the published development token": write("devtoken", "BUILDER_TOKEN="+config.DevBuilderToken+"\n", 0o600),
		"no token":                        write("none", "OTHER=1\n", 0o600),
	} {
		if _, err := loadToken(false, path); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestBuilderNeedsAWorkFolderAndAnImage(t *testing.T) {
	var out, errOut bytes.Buffer

	if code := run(context.Background(), []string{"--dev"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "--work-dir") {
		t.Fatalf("code = %d, stderr = %q", code, errOut.String())
	}
}

func TestRelayNeedsASocket(t *testing.T) {
	var errOut bytes.Buffer

	if code := runRelay([]string{"--", "true"}, &errOut); code != 2 {
		t.Fatalf("code = %d", code)
	}
}
