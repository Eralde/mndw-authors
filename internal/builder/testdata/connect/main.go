// Command connect is the client of the relay test. It runs inside a container, behind the relay, and asks the proxy
// for a tunnel to one host, then sends "ping" through it. It exists because the test must not depend on a tool (nc,
// bash) that one build image has and another must not have.
//
// Usage: connect <host>
//
// It prints the status line of the proxy's answer and, when the tunnel was opened, what the other end sent back.
package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: connect <host>")
		os.Exit(2)
	}

	host := os.Args[1]

	conn, err := net.DialTimeout("tcp", "127.0.0.1:3128", 5*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	if _, err = fmt.Fprintf(conn, "CONNECT %[1]s:443 HTTP/1.1\r\nHost: %[1]s:443\r\n\r\n", host); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	reader := bufio.NewReader(conn)

	status, err := reader.ReadString('\n')
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Println(strings.TrimSpace(status))

	// The rest of the answer's header, up to the empty line.
	for {
		line, readErr := reader.ReadString('\n')

		if readErr != nil || strings.TrimSpace(line) == "" {
			break
		}
	}

	if !strings.Contains(status, " 200") {
		return
	}

	if _, err = io.WriteString(conn, "ping"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	reply := make([]byte, 4)

	if _, err = io.ReadFull(reader, reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Println(string(reply))
}
