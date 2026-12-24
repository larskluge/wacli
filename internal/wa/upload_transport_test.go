package wa

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// slowUploadServer takes one byte of the body each pause and answers after
// answerPause, unless the request ends first.
func slowUploadServer(pause, answerPause time.Duration) roundTripperFunc {
	wait := func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}
	return func(req *http.Request) (*http.Response, error) {
		for one := make([]byte, 1); ; {
			_, err := req.Body.Read(one)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			if err := wait(req.Context(), pause); err != nil {
				return nil, err
			}
		}
		if err := wait(req.Context(), answerPause); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	}
}

// The other tests give the client a media server of their own, so this one
// alone holds the client to the watched transport.
func TestClientWatchesItsUploads(t *testing.T) {
	c, err := New(Options{StorePath: newPairedSessionStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	transport := reflect.ValueOf(c.client).Elem().FieldByName("mediaHTTP").Elem().FieldByName("Transport").Elem()
	if got, want := transport.Type(), reflect.TypeFor[uploadTransport](); got != want {
		t.Fatalf("media goes through %v, want %v", got, want)
	}
}

func TestUploadIsCutBySilenceNotByLength(t *testing.T) {
	tests := []struct {
		name               string
		pause, answerPause time.Duration
		wantErr            error
		wantAfter          time.Duration
	}{
		{name: "slow but moving for hours", pause: 50 * time.Second, wantAfter: 200 * 50 * time.Second},
		{name: "stopped", pause: time.Hour, wantErr: errUploadStalled, wantAfter: uploadSilenceLimit},
		{name: "answered late", answerPause: 4 * time.Minute, wantAfter: 4 * time.Minute},
		{name: "never answered", answerPause: time.Hour, wantErr: errUploadStalled, wantAfter: uploadAnswerLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://media.example/upload", strings.NewReader(strings.Repeat("x", 200)))
				if err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				resp, err := uploadTransport{base: slowUploadServer(tt.pause, tt.answerPause)}.RoundTrip(req)
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				if took := time.Since(started); took != tt.wantAfter {
					t.Fatalf("ended after %s, want %s", took, tt.wantAfter)
				}
				if err == nil {
					_ = resp.Body.Close()
				}
			})
		})
	}
}

func TestUploadBodyCanBeSentAgainFromTheStart(t *testing.T) {
	const content = "synthetic media content"
	path := filepath.Join(t.TempDir(), "media.bin")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://media.example/upload", file)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(content))

	resp, err := uploadTransport{base: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if _, err := io.CopyN(io.Discard, req.Body, 9); err != nil {
			return nil, err
		}
		again, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: again}, nil
	})}.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got, err := io.ReadAll(resp.Body); err != nil || string(got) != content {
		t.Fatalf("second body = %q, %v; want the whole content", got, err)
	}
}
