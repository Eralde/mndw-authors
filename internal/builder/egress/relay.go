package egress

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
)

// Relay runs inside a build container. The container has no network, only its own loopback and one Unix socket that
// the builder mounted; Relay listens on a loopback address and passes every connection to that socket, then runs the
// command (git, pnpm, go) with HTTPS_PROXY pointing at the loopback address. It returns the exit code of the command
// and ends the listener with it.
func Relay(listen, socket string, command []string, stderr io.Writer) int {
	if len(command) == 0 {
		_, _ = fmt.Fprintln(stderr, "relay: a command is required")

		return 2
	}

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "relay: listen: %v\n", err)

		return 2
	}

	defer func() { _ = ln.Close() }()

	go acceptRelayed(ln, socket)

	cmd := exec.Command(command[0], command[1:]...)

	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err = cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "relay: start the command: %v\n", err)

		return 127
	}

	signals := make(chan os.Signal, 1)

	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		for sig := range signals {
			_ = cmd.Process.Signal(sig)
		}
	}()

	err = cmd.Wait()

	signal.Stop(signals)
	close(signals)

	var exit *exec.ExitError

	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	default:
		return 1
	}
}

func acceptRelayed(ln net.Listener, socket string) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}

		go func() {
			defer func() { _ = conn.Close() }()

			upstream, dialErr := net.Dial("unix", socket)

			if dialErr != nil {
				return
			}

			defer func() { _ = upstream.Close() }()

			var wg sync.WaitGroup

			wg.Add(2)

			go func() {
				defer wg.Done()

				_, _ = io.Copy(upstream, conn)

				closeWrite(upstream)
			}()

			go func() {
				defer wg.Done()

				_, _ = io.Copy(conn, upstream)

				closeWrite(conn)
			}()

			wg.Wait()
		}()
	}
}
