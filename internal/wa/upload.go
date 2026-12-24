package wa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"go.mau.fi/whatsmeow"
)

const (
	// uploadSilenceLimit cuts an upload that has stopped moving. An upload has
	// no limit on its whole length: a large file over a slow link takes as long
	// as its bytes take.
	uploadSilenceLimit = time.Minute
	// uploadAnswerLimit is how long the media server may take to answer once the
	// last byte was read, which is before that byte has left the socket's buffer.
	uploadAnswerLimit = 5 * time.Minute
)

var errUploadStalled = errors.New("upload stalled: the media server stopped taking or answering it")

// Upload encrypts and uploads data held in memory. Files go through
// UploadReader or UploadNewsletterReader.
func (c *Client) Upload(ctx context.Context, data []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	cli, err := c.connectedForUpload()
	if err != nil {
		return whatsmeow.UploadResponse{}, err
	}
	resp, err := cli.Upload(ctx, data, mediaType)
	return resp, uploadError(err)
}

// UploadReader encrypts plaintext into a temporary file in os.TempDir and
// uploads that, so memory stays constant whatever the size. The temporary file
// needs disk for the encrypted copy and is gone when UploadReader returns.
func (c *Client) UploadReader(ctx context.Context, plaintext io.Reader, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	cli, err := c.connectedForUpload()
	if err != nil {
		return whatsmeow.UploadResponse{}, err
	}
	encrypted, err := newEncryptedCopy()
	if err != nil {
		return whatsmeow.UploadResponse{}, err
	}
	defer encrypted.remove()
	resp, err := cli.UploadReader(ctx, plaintext, encrypted, mediaType)
	return resp, uploadError(err)
}

// UploadNewsletterReader uploads data as it is, without the encryption channels
// do not use. It reads data twice, to hash it and to send it.
func (c *Client) UploadNewsletterReader(ctx context.Context, data io.ReadSeeker, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	cli, err := c.connectedForUpload()
	if err != nil {
		return whatsmeow.UploadResponse{}, err
	}
	resp, err := cli.UploadNewsletterReader(ctx, data, mediaType)
	return resp, uploadError(err)
}

func (c *Client) connectedForUpload() (*whatsmeow.Client, error) {
	c.mu.Lock()
	cli := c.client
	c.mu.Unlock()
	if cli == nil || !cli.IsConnected() {
		return nil, ErrNotConnected
	}
	return cli, nil
}

// uploadError drops the request URL net/http puts into its errors: it carries
// the upload's authorization.
func uploadError(err error) error {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return fmt.Errorf("upload failed: %w", requestErr.Err)
	}
	return err
}

// encryptedCopy is the temporary file an upload is encrypted into. As a request
// body it stays open until remove, so a request can be sent again from it.
type encryptedCopy struct {
	*os.File
	unlinked bool
}

func newEncryptedCopy() (*encryptedCopy, error) {
	f, err := os.CreateTemp("", "wacli-upload-*")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	// Unlinked while it is open, the file goes with the process, however that
	// ends. Windows refuses to unlink an open file: remove deletes it there.
	return &encryptedCopy{File: f, unlinked: os.Remove(f.Name()) == nil}, nil
}

func (e *encryptedCopy) Close() error { return nil }

func (e *encryptedCopy) remove() {
	err := e.File.Close()
	if !e.unlinked {
		err = errors.Join(err, os.Remove(e.Name()))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: remove temporary upload file: %v\n", err)
	}
}

// newMediaHTTPClient is whatsmeow's own media client, a clone of net/http's
// default transport without a time limit, with uploads watched.
func newMediaHTTPClient() *http.Client {
	return &http.Client{Transport: uploadTransport{base: http.DefaultTransport.(*http.Transport).Clone()}}
}

// uploadTransport adds to a request with a body what an upload streamed from a
// file needs. It is cut once it stops moving. And its body can be read again
// from the start, which net/http knows by itself only of a body in memory: so
// an upload that met a pooled connection the server had closed goes out on a
// new one instead of failing.
type uploadTransport struct{ base http.RoundTripper }

func (t uploadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return t.base.RoundTrip(req)
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	silence := time.AfterFunc(uploadSilenceLimit, func() { cancel(errUploadStalled) })
	done := func() {
		silence.Stop()
		cancel(nil)
	}
	watch := func(body io.ReadCloser) io.ReadCloser { return &uploadBody{ReadCloser: body, silence: silence} }

	watched := req.Clone(ctx)
	watched.Body = watch(req.Body)
	reopen := req.GetBody
	if file, ok := req.Body.(io.ReaderAt); ok && reopen == nil {
		reopen = func() (io.ReadCloser, error) {
			return io.NopCloser(io.NewSectionReader(file, 0, req.ContentLength)), nil
		}
	}
	if reopen != nil {
		watched.GetBody = func() (io.ReadCloser, error) {
			body, err := reopen()
			if err != nil {
				return nil, err
			}
			return watch(body), nil
		}
	}

	resp, err := t.base.RoundTrip(watched)
	if err != nil {
		defer done()
		if errors.Is(context.Cause(ctx), errUploadStalled) {
			return nil, errUploadStalled
		}
		return nil, err
	}
	resp.Body = &uploadAnswer{ReadCloser: resp.Body, done: done}
	return resp, nil
}

// uploadBody puts off the cut each time the transport takes more of the body.
type uploadBody struct {
	io.ReadCloser
	silence *time.Timer
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.silence.Reset(uploadAnswerLimit)
	} else {
		b.silence.Reset(uploadSilenceLimit)
	}
	return n, err
}

// uploadAnswer ends the watch with the answer's body.
type uploadAnswer struct {
	io.ReadCloser
	done func()
}

func (a *uploadAnswer) Close() error {
	defer a.done()
	return a.ReadCloser.Close()
}
