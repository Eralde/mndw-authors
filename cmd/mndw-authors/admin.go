package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/eralde/mndw-authors/internal/accounts"
	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/store"
)

func commandStart(args []string) int {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "job" && (args[i+1] == "enqueue" || args[i+1] == "show") {
			return i
		}

		if args[i] == "admin" && (args[i+1] == "grant" || args[i+1] == "revoke" || args[i+1] == "reset-totp") {
			return i
		}

		if args[i] == "plugin" && args[i+1] == "free" {
			return i
		}

		if args[i] == "account" && (args[i+1] == "block" || args[i+1] == "unblock" || args[i+1] == "delete" || args[i+1] == "export") {
			return i
		}
	}

	return -1
}

func runOperatorCommand(ctx context.Context, settings config.Settings, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if args[0] == "job" {
		return runJobCommand(ctx, settings, args, stdout, stderr)
	}

	if settings.DataDir == "" {
		return commandFailure(stderr, "server command", 0, "--data-dir is required; commands never create a database")
	}

	if args[0] == "plugin" {
		return runPluginCommand(ctx, settings, args, stdin, stdout, stderr)
	}

	if len(args) < 3 {
		return commandFailure(stderr, "server command", 0, "expected an admin or account command and an account")
	}

	command := args[0] + " " + args[1]
	targetArgs := make([]string, 0, len(args)-2)
	confirmed := false

	for _, arg := range args[2:] {
		if arg == "--yes" {
			confirmed = true

			continue
		}

		targetArgs = append(targetArgs, arg)
	}

	if len(targetArgs) != 1 {
		return commandFailure(stderr, command, 0, "expected exactly one account address or author id")
	}

	target := targetArgs[0]

	if confirmed && command != "account delete" {
		return commandFailure(stderr, command, 0, "--yes is only valid for account delete")
	}

	db, err := store.OpenExisting(ctx, filepath.Join(settings.DataDir, config.DatabaseFile))
	if err != nil {
		return commandFailure(stderr, command, 0, err.Error())
	}

	defer func() { _ = db.Close() }()

	key, err := settings.AdminTOTPKeyBytes()
	if err != nil {
		return commandFailure(stderr, command, 0, err.Error())
	}

	management, err := accounts.NewManagement(accounts.ManagementOptions{
		Store:   db,
		Clock:   clock.System{},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		TOTPKey: key,
		Dev:     settings.Dev,
		JobsDir: filepath.Join(settings.DataDir, jobsFolder),
	})
	if err != nil {
		return commandFailure(stderr, command, 0, err.Error())
	}

	accountID, lookupErr := management.LookupID(ctx, target)

	if lookupErr != nil {
		return commandFailure(stderr, command, accountID, lookupErr.Error())
	}

	var output string
	var jsonOutput []byte

	switch command {
	case "admin grant":
		accountID, output, err = management.GrantAdmin(ctx, target)
	case "admin revoke":
		accountID, err = management.RevokeAdmin(ctx, target)
	case "admin reset-totp":
		accountID, output, err = management.ResetTOTP(ctx, target)
	case "account block":
		accountID, err = management.BlockAccount(ctx, target)
	case "account unblock":
		accountID, err = management.UnblockAccount(ctx, target)
	case "account delete":
		if !confirmed {
			email, emailErr := management.LookupEmail(ctx, target)

			if emailErr != nil {
				return commandFailure(stderr, command, accountID, emailErr.Error())
			}

			if !confirmAccountDeletion(stdin, stdout, email) {
				return commandFailure(stderr, command, accountID, "address did not match; account was not deleted")
			}
		}

		accountID, err = management.DeleteAccount(ctx, target)
	case "account export":
		accountID, jsonOutput, err = management.ExportAccount(ctx, target)
	default:
		return commandFailure(stderr, command, accountID, "unknown command")
	}

	if err != nil {
		return commandFailure(stderr, command, accountID, err.Error())
	}

	if output != "" {
		if _, err = fmt.Fprintf(stdout, "One-use enrollment code (expires in 24 hours): %s\n", output); err != nil {
			return commandFailure(stderr, command, accountID, "could not write command output")
		}
	}

	if jsonOutput != nil {
		if _, err = stdout.Write(jsonOutput); err != nil {
			return commandFailure(stderr, command, accountID, "could not write command output")
		}
	}

	_, _ = fmt.Fprintf(stderr, "mndw-authors: %s account=%d ok\n", command, accountID)

	return 0
}

func confirmAccountDeletion(input io.Reader, output io.Writer, email string) bool {
	_, _ = fmt.Fprintf(output, "Type the account address to confirm deletion: ")
	line, err := bufio.NewReader(input).ReadString('\n')

	return (err == nil || err == io.EOF) && strings.EqualFold(strings.TrimSpace(line), strings.TrimSpace(email))
}

func commandFailure(output io.Writer, command string, accountID int64, reason string) int {
	_, _ = fmt.Fprintf(output, "mndw-authors: %s account=%d: %s\n", command, accountID, strings.ReplaceAll(reason, "\n", " "))

	return 2
}
