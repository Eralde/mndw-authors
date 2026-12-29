package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/plugins"
	"github.com/eralde/mndw-authors/internal/store"
)

// runPluginCommand runs "plugin free <name> [--yes]". The name goes to the output with the address of the account that
// held it, so that the operator can write to the author; the status line on standard error names no address.
func runPluginCommand(ctx context.Context, settings config.Settings, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	const command = "plugin free"

	confirmed := false
	names := []string{}

	for _, arg := range args[2:] {
		if arg == "--yes" {
			confirmed = true

			continue
		}

		names = append(names, arg)
	}

	if len(names) != 1 {
		return commandFailure(stderr, command, 0, "expected exactly one plugin name")
	}

	db, err := store.OpenExisting(ctx, filepath.Join(settings.DataDir, config.DatabaseFile))
	if err != nil {
		return commandFailure(stderr, command, 0, err.Error())
	}

	defer func() { _ = db.Close() }()

	var confirm func(plugins.Freed) bool

	if !confirmed {
		// The prompt goes to standard output, where the operator sees it when standard error is in the command log. It
		// names the account id of the holder and no address.
		confirm = func(freed plugins.Freed) bool { return confirmPluginName(stdin, stdout, freed.Name, freed.AccountID) }
	}

	freed, err := plugins.Free(ctx, db, names[0], confirm)

	var lookalike *plugins.NameLookalikeError

	switch {
	case errors.As(err, &lookalike):
		return commandFailure(stderr, command, 0, fmt.Sprintf("no plugin has this exact name; the registered name is %s", lookalike.Exact))
	case errors.Is(err, plugins.ErrNameUnknown):
		return commandFailure(stderr, command, 0, "no plugin has this name")
	case errors.Is(err, plugins.ErrNameApproved):
		return commandFailure(stderr, command, freed.AccountID, "the plugin has an approved version: its name stays with the author")
	case errors.Is(err, plugins.ErrSubmissionOpen):
		return commandFailure(stderr, command, freed.AccountID, "the plugin has an open submission: reject or cancel it first")
	case errors.Is(err, plugins.ErrChangedHands):
		return commandFailure(stderr, command, freed.AccountID, err.Error())
	case errors.Is(err, plugins.ErrNotConfirmed):
		return commandFailure(stderr, command, freed.AccountID, "the name did not match; the name was not freed")
	case err != nil:
		return commandFailure(stderr, command, freed.AccountID, err.Error())
	}

	_, _ = fmt.Fprintf(stderr, "mndw-authors: %s account=%d name=%s ok\n", command, freed.AccountID, freed.Name)

	// The name is freed by now: when the output cannot be written the address is lost, and the log line above says
	// which account to look up.
	if _, err = fmt.Fprintf(stdout, "Freed the name %s. It was held by %s.\n", freed.Name, freed.Email); err != nil {
		return commandFailure(stderr, command, freed.AccountID, "the name was freed, but the output could not be written")
	}

	return 0
}

func confirmPluginName(input io.Reader, output io.Writer, name string, accountID int64) bool {
	_, _ = fmt.Fprintf(output, "The name is held by account %d. Type the plugin name to confirm: ", accountID)
	line, err := bufio.NewReader(input).ReadString('\n')

	return (err == nil || err == io.EOF) && strings.TrimSpace(line) == name
}
