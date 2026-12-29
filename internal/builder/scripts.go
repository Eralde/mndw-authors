package builder

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed scripts/*.sh
var scriptFiles embed.FS

// Exit codes of the stage scripts. A script says why it failed with one of these and nothing else; the builder turns
// the number into a failure code and never reads text of a container for it.
const (
	exitTagNotFound      = 11
	exitTagNotCommit     = 12
	exitTagMoved         = 13
	exitNoRoom           = 14
	exitUnavailable      = 21
	exitBadArguments     = 22
	exitLockfileMissing  = 31
	exitGoSumMissing     = 32
	exitInstallFailed    = 41
	exitDownloadFailed   = 42
	exitToolchain        = 43
	exitUnpackFailed     = 44
	exitDiffFailed       = 45
	exitBuildFailed      = 61
	exitOutOfMemory      = 62
	exitNoArchive        = 63
	exitCheckLockMissing = 71
	exitCheckInvalid     = 72
	// exitKilled is what a container that the kernel stopped for memory shows: 128 and SIGKILL.
	exitKilled = 137
)

// writeScripts puts the stage scripts in a folder the containers mount read only. The folder is made again at every
// start, so a script is always the one this program carries.
func writeScripts(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("builder: clear the script folder: %w", err)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // read by the container's user, not secret
		return fmt.Errorf("builder: create the script folder: %w", err)
	}

	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // see above
		return fmt.Errorf("builder: set the mode of the script folder: %w", err)
	}

	entries, err := fs.ReadDir(scriptFiles, "scripts")
	if err != nil {
		return fmt.Errorf("builder: read the embedded scripts: %w", err)
	}

	for _, entry := range entries {
		data, readErr := fs.ReadFile(scriptFiles, "scripts/"+entry.Name())

		if readErr != nil {
			return fmt.Errorf("builder: read a script: %w", readErr)
		}

		path := filepath.Join(dir, entry.Name())

		if err = os.WriteFile(path, data, 0o644); err != nil { //nolint:gosec // see above
			return fmt.Errorf("builder: write a script: %w", err)
		}

		// The process umask must not take the read bit from the container's user.
		if err = os.Chmod(path, 0o644); err != nil { //nolint:gosec // see above
			return fmt.Errorf("builder: set the mode of a script: %w", err)
		}
	}

	return nil
}
