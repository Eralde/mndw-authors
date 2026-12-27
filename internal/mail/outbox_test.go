package mail

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
)

func newOutbox(t *testing.T) *Outbox {
	t.Helper()

	o, err := NewOutbox(t.TempDir()+"/outbox", "authors@example.org", clock.NewFake(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}

	return o
}

func TestOutboxWritesOneFilePerLetter(t *testing.T) {
	o := newOutbox(t)

	letters := []Message{
		{To: "ann@example.org", Subject: "Confirm your address", Text: "Open the link.\nIt works once."},
		{To: "bob@example.org", Subject: "Подтвердите адрес", Text: "Откройте ссылку."},
	}

	for _, m := range letters {
		if err := o.Send(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}

	files, err := os.ReadDir(o.Dir())
	if err != nil || len(files) != len(letters) {
		t.Fatalf("want %d files, got %d (%v)", len(letters), len(files), err)
	}

	got, err := ReadOutbox(o.Dir())
	if err != nil {
		t.Fatal(err)
	}

	for i, want := range letters {
		if got[i].To != want.To || got[i].Subject != want.Subject || got[i].Text != want.Text {
			t.Errorf("letter %d did not survive the file: want %+v, got %+v", i, want, got[i])
		}
	}
}

func TestOutboxRefusesLineBreaksInHeaders(t *testing.T) {
	o := newOutbox(t)

	for _, m := range []Message{
		{To: "ann@example.org\r\nBcc: spy@example.org", Subject: "x", Text: "x"},
		{To: "ann@example.org", Subject: "x\nBcc: spy@example.org", Text: "x"},
	} {
		if err := o.Send(context.Background(), m); !errors.Is(err, ErrInvalidHeader) {
			t.Errorf("want ErrInvalidHeader for %+v, got %v", m, err)
		}
	}

	if files, _ := os.ReadDir(o.Dir()); len(files) != 0 {
		t.Error("a refused letter must not leave a file")
	}
}
