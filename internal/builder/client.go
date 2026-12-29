package builder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
)

// ErrLeaseLost means the service no longer holds the job for this builder: the lease ran out, the job was canceled or it
// is final. The builder stops the job and sends nothing more for it.
var ErrLeaseLost = errors.New("the lease is gone")

// Client talks to the service's socket.
type Client struct {
	http  *http.Client
	token string
	base  string
}

// NewClient makes a client for a Unix socket. The token is the worker token; it is sent in a header and is never part
// of an error.
func NewClient(socket, token string) *Client {
	return &Client{
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socket)
				},
				MaxIdleConns:    2,
				IdleConnTimeout: 30 * time.Second,
			},
		},
		token: token,
		base:  "http://builder",
	}
}

func (c *Client) request(ctx context.Context, method, path, lease string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, fmt.Errorf("builder: build a request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.token)

	if lease != "" {
		req.Header.Set(jobs.LeaseHeader, lease)
	}

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("builder: call the service: %w", unwrapURL(err))
	}

	return resp, nil
}

// unwrapURL drops the request address from a client error, so no text of the call is in the error.
func unwrapURL(err error) error {
	var urlErr interface{ Unwrap() error }

	if errors.As(err, &urlErr) {
		return urlErr.Unwrap()
	}

	return err
}

func statusError(resp *http.Response) error {
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusConflict {
		return ErrLeaseLost
	}

	return fmt.Errorf("builder: the service answered %d", resp.StatusCode)
}

// Take asks for a job. It returns nil when none waits.
func (c *Client) Take(ctx context.Context) (*jobs.TakeResponse, error) {
	resp, err := c.request(ctx, http.MethodPost, "/v1/take", "", bytes.NewReader([]byte("{}")), "application/json")
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusNoContent {
		_ = resp.Body.Close()

		return nil, nil
	}

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}

	defer func() { _ = resp.Body.Close() }()

	var out jobs.TakeResponse

	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("builder: read the job: %w", err)
	}

	return &out, nil
}

// Progress sends a heartbeat with the stage, the commit and a piece of the log.
func (c *Client) Progress(ctx context.Context, id int64, lease string, req jobs.ProgressRequest) error {
	raw, err := encodeJSON(req)
	if err != nil {
		return fmt.Errorf("builder: encode progress: %w", err)
	}

	resp, err := c.request(ctx, http.MethodPost, "/v1/jobs/"+strconv.FormatInt(id, 10)+"/progress", lease, bytes.NewReader(raw), "application/json")
	if err != nil {
		return err
	}

	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}

	_ = resp.Body.Close()

	return nil
}

// Previous downloads the previous snapshot into dst.
func (c *Client) Previous(ctx context.Context, id int64, lease string, dst io.Writer) (int64, string, error) {
	resp, err := c.request(ctx, http.MethodGet, "/v1/jobs/"+strconv.FormatInt(id, 10)+"/previous", lease, nil, "")
	if err != nil {
		return 0, "", err
	}

	if resp.StatusCode != http.StatusOK {
		return 0, "", statusError(resp)
	}

	defer func() { _ = resp.Body.Close() }()

	n, err := io.Copy(dst, resp.Body)
	if err != nil {
		return 0, "", fmt.Errorf("builder: download the previous snapshot: %w", err)
	}

	return n, resp.Header.Get("X-Mndw-Sha256"), nil
}

// Result is what the builder sends at the end of a job.
type Result struct {
	Meta         jobs.ResultMeta
	SnapshotPath string
	EntryPath    string
	Diff         *Diff
	Archives     []Archive
}

// SendResult sends the result as one multipart body, streamed from the files.
func (c *Client) SendResult(ctx context.Context, id int64, lease string, res Result) error {
	reader, writer := io.Pipe()
	form := multipart.NewWriter(writer)

	go func() {
		writer.CloseWithError(writeResult(form, res)) //nolint:errcheck // the reader sees the error
	}()

	resp, err := c.request(ctx, http.MethodPost, "/v1/jobs/"+strconv.FormatInt(id, 10)+"/result", lease, reader, form.FormDataContentType())
	if err != nil {
		_ = reader.CloseWithError(err)

		return err
	}

	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}

	_ = resp.Body.Close()

	return nil
}

func writeResult(form *multipart.Writer, res Result) error {
	part := func(name string) (io.Writer, error) {
		header := textproto.MIMEHeader{}

		header.Set("Content-Disposition", `form-data; name="`+name+`"`)
		header.Set("Content-Type", "application/octet-stream")

		return form.CreatePart(header)
	}

	raw, err := encodeJSON(res.Meta)
	if err != nil {
		return fmt.Errorf("encode the result: %w", err)
	}

	w, err := part("meta")
	if err != nil {
		return err
	}

	if _, err = w.Write(raw); err != nil {
		return err
	}

	if res.SnapshotPath != "" {
		if err = sendFile(part, "snapshot", res.SnapshotPath); err != nil {
			return err
		}
	}

	if res.Diff != nil {
		for _, file := range []struct {
			name string
			data []byte
		}{{"patch", res.Diff.Patch}, {"lockfiles", res.Diff.Locks}} {
			if w, err = part(file.name); err != nil {
				return err
			}

			if _, err = w.Write(file.data); err != nil {
				return err
			}
		}
	}

	// The parts come in the service's fixed order, which is the order of the targets' names: the archive of a plugin
	// without a backend (no target), then one per target. The order of the stream the build wrote is the author's.
	archives := slices.Clone(res.Archives)

	slices.SortFunc(archives, func(a, b Archive) int { return strings.Compare(a.Target, b.Target) })

	for _, archive := range archives {
		name := "archive"

		if archive.Target != "" {
			name += "-" + archive.Target
		}

		if err = sendFile(part, name, archive.Path); err != nil {
			return err
		}
	}

	if res.EntryPath != "" {
		if err = sendFile(part, "entry", res.EntryPath); err != nil {
			return err
		}
	}

	return form.Close()
}

// sendFile writes a file of the job's folder as a part of the result.
func sendFile(part func(name string) (io.Writer, error), name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open the file of part %s: %w", name, err)
	}

	defer func() { _ = f.Close() }()

	w, err := part(name)
	if err != nil {
		return err
	}

	_, err = io.Copy(w, f)

	return err
}

// encodeJSON writes a value as JSON without turning "<", ">" and "&" into six-byte escapes: a log full of them would
// otherwise be six times its size and go over the body cap of the socket.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)

	enc.SetEscapeHTML(false)

	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}

	return buf.Bytes(), nil
}
