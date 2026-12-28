package jobs

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
)

// Listen opens the builder's Unix socket. Its folder is made with mode 0750 when it is missing (a service manager
// normally makes it). A leftover socket file of an earlier run is removed; anything else at that path is an error and
// is left alone. With a group the socket is mode 0660 for that group, otherwise 0600 for the owner only.
func Listen(socket, group string) (net.Listener, error) {
	if !filepath.IsAbs(socket) {
		return nil, errors.New("jobs: the socket path must be absolute")
	}

	if err := os.MkdirAll(filepath.Dir(socket), 0o750); err != nil {
		return nil, fmt.Errorf("jobs: create the socket folder: %w", err)
	}

	info, err := os.Lstat(socket)

	switch {
	case err == nil && info.Mode().Type() != os.ModeSocket:
		return nil, errors.New("jobs: the socket path is taken by something that is not a socket")
	case err == nil:
		if err = os.Remove(socket); err != nil {
			return nil, fmt.Errorf("jobs: remove the old socket: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("jobs: look at the socket path: %w", err)
	}

	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("jobs: listen: %w", err)
	}

	mode := os.FileMode(0o600)

	if group != "" {
		g, lookupErr := user.LookupGroup(group)

		if lookupErr != nil {
			_ = ln.Close()

			return nil, fmt.Errorf("jobs: find the socket group: %w", lookupErr)
		}

		gid, convErr := strconv.Atoi(g.Gid)

		if convErr != nil {
			_ = ln.Close()

			return nil, fmt.Errorf("jobs: read the socket group: %w", convErr)
		}

		if err = os.Chown(socket, -1, gid); err != nil {
			_ = ln.Close()

			return nil, fmt.Errorf("jobs: give the socket to its group: %w", err)
		}

		mode = 0o660
	}

	if err = os.Chmod(socket, mode); err != nil {
		_ = ln.Close()

		return nil, fmt.Errorf("jobs: set the socket mode: %w", err)
	}

	return ln, nil
}
