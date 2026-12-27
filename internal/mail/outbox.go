package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/eralde/mndw-authors/internal/clock"
)

// Outbox is the development sender: it writes every letter as one .eml file in a folder instead of sending it.
type Outbox struct {
	dir   string
	from  string
	clock clock.Clock
	seq   atomic.Uint64
}

// NewOutbox creates the folder (mode 0700) and returns the sender. from is the sender address, "Name <a@b>" or "a@b".
func NewOutbox(dir, from string, clk clock.Clock) (*Outbox, error) {
	if _, err := stdmail.ParseAddress(from); err != nil {
		return nil, errors.New("the sender address is not an address")
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create the outbox folder: %w", err)
	}

	return &Outbox{dir: dir, from: from, clock: clk}, nil
}

// Dir is the folder the letters go to.
func (o *Outbox) Dir() string {
	return o.dir
}

// Send writes the letter to a new file; the file names sort in the order the letters were sent.
func (o *Outbox) Send(_ context.Context, m Message) error {
	if err := checkHeaders(m); err != nil {
		return err
	}

	now := o.clock.Now().UTC()

	id := make([]byte, 12)

	if _, err := rand.Read(id); err != nil {
		return fmt.Errorf("make a message id: %w", err)
	}

	var body bytes.Buffer

	qp := quotedprintable.NewWriter(&body)
	_, _ = io.WriteString(qp, strings.ReplaceAll(m.Text, "\r\n", "\n"))
	_ = qp.Close()

	var msg bytes.Buffer

	fmt.Fprintf(&msg, "From: %s\r\n", o.from)
	fmt.Fprintf(&msg, "To: %s\r\n", m.To)
	fmt.Fprintf(&msg, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", m.Subject))
	fmt.Fprintf(&msg, "Date: %s\r\n", now.Format("Mon, 02 Jan 2006 15:04:05 -0700"))
	fmt.Fprintf(&msg, "Message-ID: <%s@localhost.invalid>\r\n", hex.EncodeToString(id))
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	msg.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
	msg.Write(body.Bytes())

	return o.write(now.Format("20060102T150405.000000000Z"), msg.Bytes())
}

// write creates the file exclusively: the counter makes the names unique within one outbox, and a file that
// already exists is an error, never an overwritten letter.
func (o *Outbox) write(stamp string, data []byte) error {
	name := fmt.Sprintf("%s-%06d.eml", stamp, o.seq.Add(1))

	f, err := os.OpenFile(filepath.Join(o.dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write the letter: %w", err)
	}

	if _, err = f.Write(data); err != nil {
		_ = f.Close()

		return fmt.Errorf("write the letter: %w", err)
	}

	if err = f.Close(); err != nil {
		return fmt.Errorf("write the letter: %w", err)
	}

	return nil
}

// Letter is a letter read back from an outbox folder.
type Letter struct {
	File    string
	To      string
	Subject string
	Text    string
}

// ReadOutbox reads every .eml file of a folder, oldest first. Tests use it to find the letter a request sent.
func ReadOutbox(dir string) ([]Letter, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var letters []Letter

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".eml") {
			continue
		}

		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}

		msg, err := stdmail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}

		text, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}

		subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}

		letters = append(letters, Letter{
			File:    e.Name(),
			To:      msg.Header.Get("To"),
			Subject: subject,
			Text:    strings.ReplaceAll(string(text), "\r\n", "\n"),
		})
	}

	sort.Slice(letters, func(i, j int) bool { return letters[i].File < letters[j].File })

	return letters, nil
}
