package mail

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/config"
)

const (
	testKey     = "test-key-0000"
	testProject = "test-project-id"
	testAddress = "reader@example.org"
	testSubject = "A subject of private words"
	testText    = "private words in the letter"
	acceptedID  = "mail-id-1234"
)

var testMessage = Message{To: testAddress, Subject: testSubject, Text: testText}

// providerAt starts a fake provider. handler runs for every request; the returned counter says how many arrived.
func providerAt(t *testing.T, handler http.HandlerFunc) (*Scaleway, *atomic.Int32, *bytes.Buffer) {
	t.Helper()

	s, requests, _, logged := providerWithConnections(t, handler)

	return s, requests, logged
}

// providerWithConnections is providerAt that also counts the connections the client opened.
func providerWithConnections(t *testing.T, handler http.HandlerFunc) (*Scaleway, *atomic.Int32, *atomic.Int32, *bytes.Buffer) {
	t.Helper()

	var requests, connections atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

		// The server notices a client that hung up only once the body is read; the handlers that wait for it need that.
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))

		handler(w, r)
	}))

	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}

	srv.Start()
	t.Cleanup(srv.Close)

	var logged bytes.Buffer

	s, err := NewScaleway(ScalewayOptions{
		From:      "mndw authors <authors@example.org>",
		ProjectID: testProject,
		APIKey:    config.NewSecret(testKey),
		Logger:    slog.New(slog.NewTextHandler(&logged, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	s.base = srv.URL
	s.timeout = 5 * time.Second
	s.retryWait = 0

	return s, &requests, &connections, &logged
}

func accepted(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"emails":[{"id":"`+acceptedID+`","rcpt_to":"`+testAddress+`","status":"new"}]}`)
}

func TestScalewayRequestAndSuccess(t *testing.T) {
	var got struct {
		method, path, key, contentType string
		body                           map[string]any
	}

	s, requests, logged := providerAt(t, func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path = r.Method, r.URL.Path
		got.key, got.contentType = r.Header.Get("X-Auth-Token"), r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&got.body)

		accepted(w, r)
	})

	if err := s.Send(context.Background(), testMessage); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"from":       map[string]any{"name": "mndw authors", "email": "authors@example.org"},
		"to":         []any{map[string]any{"email": testAddress}},
		"subject":    testSubject,
		"text":       testText,
		"project_id": testProject,
	}

	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got.body)

	if got.method != http.MethodPost || got.path != "/transactional-email/v1alpha1/regions/fr-par/emails" ||
		got.key != testKey || got.contentType != "application/json" || string(gotJSON) != string(wantJSON) {
		t.Errorf("unexpected request: %+v\nwant body %s", got, wantJSON)
	}

	if requests.Load() != 1 {
		t.Errorf("one letter is one request, got %d", requests.Load())
	}

	if !strings.Contains(logged.String(), acceptedID) || strings.Contains(logged.String(), testAddress) {
		t.Errorf("the log must name the provider's id and never the address: %q", logged.String())
	}

	if scalewayHost != "https://api.scaleway.com" {
		t.Errorf("the key goes to the provider's host only, got %q", scalewayHost)
	}
}

func TestScalewayErrors(t *testing.T) {
	const leak = "the raw answer repeats " + testAddress

	const (
		key      = "the mail provider refused the key, its rights or the project id"
		quota    = "the mail provider's quota is used up"
		refused  = "the mail provider refused the message"
		failed   = "the mail provider answered with an error"
		maybeEnd = ": the letter may have been accepted"
	)

	cases := []struct {
		name   string
		status int
		body   string
		header http.Header
		want   string
		taken  bool
	}{
		{"wrong key", 401, `{"type":"denied_authentication","message":"` + leak + `"}`, nil, key + " (HTTP 401, denied_authentication)", false},
		{"no rights", 403, `{"type":"permissions_denied","message":"` + leak + `"}`, nil, key + " (HTTP 403, permissions_denied)", false},
		{"quota", 403, `{"type":"quotas_exceeded","message":"` + leak + `"}`, nil, quota + " (HTTP 403, quotas_exceeded)", false},
		{"too many requests", 429, `{"message":"` + leak + `"}`, nil, quota + " (HTTP 429)", false},
		{"refused message", 400, `{"type":"invalid_arguments","message":"` + leak + `"}`, nil, refused + " (HTTP 400, invalid_arguments)", false},
		{"server failure", 500, `{"type":"internal","message":"` + leak + `"}`, nil, failed + " (HTTP 500, internal)" + maybeEnd, true},
		{"bad gateway, not JSON", 502, leak, nil, failed + " (HTTP 502)" + maybeEnd, true},
		{"a type that is not a type", 400, `{"type":"` + leak + `"}`, nil, refused + " (HTTP 400)", false},
		{"a redirect is not followed", 302, "", http.Header{"Location": {"http://127.0.0.1:1/elsewhere"}}, failed + " (HTTP 302)" + maybeEnd, true},
		{"an error answer that is too long", 400, `{"type":"invalid_arguments","pad":"` + strings.Repeat("x", maxAnswerBytes) + leak + `"}`, nil, refused + " (HTTP 400)", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, requests, _ := providerAt(t, func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.header {
					w.Header()[k] = v
				}

				w.WriteHeader(tc.status)

				_, _ = io.WriteString(w, tc.body)
			})

			err := s.Send(context.Background(), testMessage)

			if err == nil || err.Error() != tc.want {
				t.Fatalf("want %q, got %v", tc.want, err)
			}

			// A 4xx refusal says that no letter was taken; anything else leaves it open.
			if errors.Is(err, ErrMaybeTaken) != tc.taken {
				t.Errorf("may the letter have been taken: want %v, got %v", tc.taken, !tc.taken)
			}

			// The letter may have been accepted: no answer is a reason to send it again.
			if requests.Load() != 1 {
				t.Errorf("a refused or failed letter is sent once, got %d requests", requests.Load())
			}
		})
	}
}

// rawProvider answers every request with the given bytes, as a broken server would.
func rawProvider(t *testing.T, answer string) *Scaleway {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()

			if acceptErr != nil {
				return
			}

			if req, readErr := http.ReadRequest(bufio.NewReader(conn)); readErr == nil {
				_, _ = io.Copy(io.Discard, req.Body)
			}

			_, _ = io.WriteString(conn, answer)

			_ = conn.Close()
		}
	}()

	s, _, _ := providerAt(t, accepted)

	s.base = "http://" + ln.Addr().String()

	return s
}

func TestScalewayBrokenAnswersNeverQuoteTheOtherSide(t *testing.T) {
	cases := map[string]string{
		"a broken status line": "HTTP/1.1 2x0 " + testAddress + "\r\n\r\n",
		"a broken header line": "HTTP/1.1 200 OK\r\nbad header " + testAddress + "\r\n\r\n",
		"a bad length":         "HTTP/1.1 200 OK\r\nContent-Length: " + testAddress + "\r\n\r\n",
		"a bad redirect":       "HTTP/1.1 302 Found\r\nLocation: https://x/%zz?to=" + testAddress + "\r\nContent-Length: 0\r\n\r\n",
		"a cut answer":         "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\n{\"emails\":",
	}

	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			err := rawProvider(t, answer).Send(context.Background(), testMessage)

			if err == nil || !errors.Is(err, ErrMaybeTaken) || strings.Contains(err.Error(), testAddress) {
				t.Errorf("want an error that says the letter may have been taken and shows nothing of the answer: %v", err)
			}
		})
	}
}

func TestScalewayDoesNotTrustAnUnknownCertificate(t *testing.T) {
	var requests atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))

	t.Cleanup(srv.Close)

	s, _, _ := providerAt(t, accepted)

	s.base = srv.URL

	err := s.Send(context.Background(), testMessage)

	if err == nil || errors.Is(err, ErrMaybeTaken) || requests.Load() != 0 || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("a failed certificate check sends nothing and says so without the text of the check: %v, %d requests", err, requests.Load())
	}
}

func TestScalewayAnswersThatAreNotOneEmail(t *testing.T) {
	cases := map[string]string{
		"too long":       `{"emails":[{"id":"` + strings.Repeat("x", maxAnswerBytes) + `"}]}`,
		"not JSON":       "accepted " + testAddress,
		"no e-mail":      `{"emails":[]}`,
		"two e-mails":    `{"emails":[{"id":"a"},{"id":"b"}]}`,
		"an empty id":    `{"emails":[{"id":""}]}`,
		"another object": `{"message":"` + testAddress + `"}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s, requests, logged := providerAt(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body)
			})

			err := s.Send(context.Background(), testMessage)
			if err == nil {
				t.Fatal("an answer without exactly one e-mail is not a success")
			}

			if !errors.Is(err, ErrMaybeTaken) || strings.Contains(err.Error(), testAddress) || strings.Contains(logged.String(), "took a letter") {
				t.Errorf("the error or the log shows private text or a success: %v %q", err, logged.String())
			}

			if requests.Load() != 1 {
				t.Errorf("the letter may have been accepted, so it is not sent again: %d requests", requests.Load())
			}
		})
	}
}

func TestScalewayReadsOnlyASmallAnswer(t *testing.T) {
	s, _, _ := providerAt(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"emails":[{"id":"a"}],"pad":"`)

		chunk := []byte(strings.Repeat("x", 4096))

		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})

	s.timeout = 3 * time.Second

	err := s.Send(context.Background(), testMessage)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an endless answer must stop at the read limit, not at the time limit: %v", err)
	}
}

func TestScalewayTimeLimit(t *testing.T) {
	s, requests, _ := providerAt(t, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})

	s.timeout = 50 * time.Millisecond

	err := s.Send(context.Background(), testMessage)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a provider that does not answer ends at the time limit, got %v", err)
	}

	if !errors.Is(err, ErrMaybeTaken) || strings.Contains(err.Error(), testAddress) || requests.Load() != 1 {
		t.Errorf("no second try after a timeout, the letter may have left, no private text: %d requests, %v", requests.Load(), err)
	}
}

func TestScalewayStopsWithItsContext(t *testing.T) {
	s, _, _ := providerAt(t, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})

	ctx, cancel := context.WithCancel(context.Background())

	time.AfterFunc(20*time.Millisecond, cancel)

	if err := s.Send(ctx, testMessage); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrMaybeTaken) {
		t.Fatalf("a canceled context must end the send, and the letter may have left, got %v", err)
	}
}

// dialer fails the first n connections the way a refused connection fails and lets the others through.
func dialer(failures int32, dials *atomic.Int32) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) <= failures {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
		}

		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
}

func TestScalewayRetriesOnlyWhenNoConnectionWasMade(t *testing.T) {
	cases := []struct {
		name     string
		failures int32
		wantErr  bool
		dials    int32
	}{
		{"one refused connection, then it works", 1, false, 2},
		{"two refused connections", 2, true, 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, requests, _ := providerAt(t, accepted)

			var dials atomic.Int32

			s.client.Transport = &http.Transport{DialContext: dialer(tc.failures, &dials)}

			err := s.Send(context.Background(), testMessage)

			if (err != nil) != tc.wantErr || dials.Load() != tc.dials {
				t.Errorf("want error %v after %d dials, got %v after %d", tc.wantErr, tc.dials, err, dials.Load())
			}

			if tc.wantErr && (!strings.Contains(err.Error(), "connect to the mail provider") || errors.Is(err, ErrMaybeTaken)) {
				t.Errorf("the error must say the provider was not reached, and that no letter left: %v", err)
			}

			if !tc.wantErr && requests.Load() != 1 {
				t.Errorf("the retried letter arrives once, got %d", requests.Load())
			}
		})
	}
}

func TestScalewayNoRetryAfterAConnectionBroke(t *testing.T) {
	var accepts atomic.Int32

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()

			if acceptErr != nil {
				return
			}

			accepts.Add(1)

			_ = conn.Close()
		}
	}()

	s, _, _ := providerAt(t, accepted)

	s.base = "http://" + ln.Addr().String()

	if err = s.Send(context.Background(), testMessage); err == nil {
		t.Fatal("a connection that breaks is a failure")
	}

	if accepts.Load() != 1 {
		t.Errorf("the client must not try again by itself, got %d connections", accepts.Load())
	}
}

func TestScalewayRefusesWhatItCannotSend(t *testing.T) {
	cases := map[string]Message{
		"a short subject":        {To: testAddress, Subject: "Too short", Text: testText},
		"a line break in the to": {To: testAddress + "\nBcc: x@example.org", Subject: testSubject, Text: testText},
		"no address":             {To: " ", Subject: testSubject, Text: testText},
	}

	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			s, requests, _ := providerAt(t, accepted)

			if err := s.Send(context.Background(), m); err == nil || errors.Is(err, ErrMaybeTaken) || requests.Load() != 0 {
				t.Errorf("no request for a letter the provider would refuse: %v, %d requests", err, requests.Load())
			}
		})
	}
}

func TestNewScalewayRefusesMissingSettings(t *testing.T) {
	good := ScalewayOptions{From: "authors@example.org", ProjectID: testProject, APIKey: config.NewSecret(testKey)}

	for name, mutate := range map[string]func(*ScalewayOptions){
		"no project": func(o *ScalewayOptions) { o.ProjectID = "" },
		"no key":     func(o *ScalewayOptions) { o.APIKey = config.Secret{} },
		"bad sender": func(o *ScalewayOptions) { o.From = "not an address" },
	} {
		opts := good

		mutate(&opts)

		if _, err := NewScaleway(opts); err == nil || strings.Contains(err.Error(), testKey) {
			t.Errorf("%s: want a refusal that hides the key, got %v", name, err)
		}
	}
}

func TestScalewayOpensAConnectionForEveryLetter(t *testing.T) {
	s, requests, connections, _ := providerWithConnections(t, accepted)

	for range 2 {
		if err := s.Send(context.Background(), testMessage); err != nil {
			t.Fatal(err)
		}
	}

	// A connection kept open after a letter would show in the time of the next one, which tells a stranger whether
	// a reset letter went out for an address.
	if requests.Load() != 2 || connections.Load() != 2 {
		t.Errorf("two letters, two connections: %d requests, %d connections", requests.Load(), connections.Load())
	}

	tr, ok := s.client.Transport.(*http.Transport)

	if !ok || tr.Proxy != nil {
		t.Errorf("the key goes to the provider and nowhere else, so no proxy from the environment")
	}
}

func TestScalewayNeverPrintsItsKey(t *testing.T) {
	s, _, _ := providerAt(t, accepted)

	var logged bytes.Buffer

	slog.New(slog.NewTextHandler(&logged, nil)).Info("sender", "sender", s, "options", ScalewayOptions{APIKey: s.key})

	for _, shown := range []string{
		fmt.Sprintf("%v", s),
		fmt.Sprintf("%+v", s),
		fmt.Sprintf("%#v", s),
		fmt.Sprintf("%+v", *s),
		logged.String(),
	} {
		if strings.Contains(shown, testKey) {
			t.Errorf("printing the sender shows the key: %q", shown)
		}
	}
}
