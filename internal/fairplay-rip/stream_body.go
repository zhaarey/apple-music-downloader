package fairplayrip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	downloadIdleTimeout = 30 * time.Second
	maxResumeAttempts   = 3
)

var ErrTimeout = errors.New("response timed out")

// streamBody resumes a broken audio GET at the next unread byte, keeping the
// original stream of bytes intact for the MP4 parser.
type streamBody struct {
	client *http.Client
	req    *http.Request
	res    *http.Response
	cancel context.CancelCauseFunc

	length   int64
	etag     string
	offset   int64
	attempts int
	readErr  error
}

func newStreamBody(client *http.Client, req *http.Request, res *http.Response, cancel context.CancelCauseFunc) *streamBody {
	b := &streamBody{client: client, req: req, res: res, cancel: cancel, length: res.ContentLength}
	etag := res.Header.Get("ETag")
	if res.StatusCode == http.StatusOK && identityEncoding(res) &&
		len(etag) >= 2 && etag[0] == '"' && etag[len(etag)-1] == '"' {
		b.etag = etag
	}
	return b
}

func identityEncoding(res *http.Response) bool {
	encoding := res.Header.Get("Content-Encoding")
	return !res.Uncompressed && (encoding == "" || strings.EqualFold(encoding, "identity"))
}

func (b *streamBody) close() {
	b.cancel(nil)
	b.res.Body.Close()
}

func (b *streamBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if b.readErr != nil {
			if b.length >= 0 && b.offset == b.length {
				return 0, io.EOF
			}
			if b.readErr == io.EOF && b.length < 0 {
				return 0, io.EOF
			}
			if b.readErr == io.EOF {
				b.readErr = io.ErrUnexpectedEOF
			}
			if b.etag == "" || b.offset == 0 || b.offset >= b.length || b.attempts == maxResumeAttempts {
				return 0, b.readErr
			}
			if err := b.resume(); err != nil {
				b.readErr = fmt.Errorf("resume audio from byte %d after %v: %w", b.offset, b.readErr, err)
				b.etag = ""
				return 0, b.readErr
			}
			b.readErr = nil
		}

		cancel := b.cancel
		timer := time.AfterFunc(downloadIdleTimeout, func() { cancel(ErrTimeout) })
		n, err := b.res.Body.Read(p)
		timer.Stop()
		b.offset += int64(n)
		if n > 0 {
			b.attempts = 0
		}
		b.readErr = err
		if n != 0 || err == nil {
			return n, nil
		}
	}
}

func (b *streamBody) resume() error {
	b.close()
	for {
		b.attempts++
		time.Sleep(250 * time.Millisecond << (b.attempts - 1))
		// The original request's context was cancelled when its body broke.
		ctx, cancel := context.WithCancelCause(context.Background())
		req := b.req.Clone(ctx)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", b.offset))
		req.Header.Set("If-Range", b.etag)
		req.Header.Set("Accept-Encoding", "identity")

		timer := time.AfterFunc(downloadIdleTimeout, func() { cancel(ErrTimeout) })
		res, err := b.client.Do(req)
		timer.Stop()
		if err != nil {
			cancel(nil)
			if b.attempts == maxResumeAttempts {
				return err
			}
			continue
		}
		expectedRange := fmt.Sprintf("bytes %d-%d/%d", b.offset, b.length-1, b.length)
		if res.StatusCode != http.StatusPartialContent ||
			res.Header.Get("Content-Range") != expectedRange ||
			res.Header.Get("ETag") != b.etag || !identityEncoding(res) ||
			(res.ContentLength >= 0 && res.ContentLength != b.length-b.offset) {
			cancel(nil)
			res.Body.Close()
			return fmt.Errorf("unexpected resume response (HTTP %d, Content-Range %q)", res.StatusCode, res.Header.Get("Content-Range"))
		}
		b.res, b.cancel = res, cancel
		return nil
	}
}
