package wa_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openclaw/wacli/internal/wa"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

const uploadTestAuth = "synthetic-upload-auth"

// uploadClient is a real client on a synthetic session whose media server is
// handler. Encrypted copies go to the returned, otherwise empty directory.
func uploadClient(t *testing.T, handler http.HandlerFunc) (client *wa.Client, tempDir string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	media := httptest.NewTLSServer(handler)
	t.Cleanup(media.Close)
	store := filepath.Join(t.TempDir(), "session.db")
	wa.PairedSessionStoreAt(t, store)
	client, err := wa.New(wa.Options{StorePath: store})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	wa.SetMediaTransport(client, media.Client().Transport)
	_, disconnect := newTransportFixture(t).connect(t, ctx, wa.RawClient(client), func(peer *ownTransportNoise, node *waBinary.Node) error {
		if node.Tag != "iq" {
			return nil
		}
		answer := waBinary.Node{Tag: "iq", Attrs: waBinary.Attrs{"id": node.Attrs["id"], "type": "result", "from": types.ServerJID}}
		if _, ok := node.GetOptionalChildByTag("media_conn"); ok {
			answer.Content = []waBinary.Node{{
				Tag:     "media_conn",
				Attrs:   waBinary.Attrs{"auth": uploadTestAuth, "ttl": "300", "auth_ttl": "300", "max_buckets": "12"},
				Content: []waBinary.Node{{Tag: "host", Attrs: waBinary.Attrs{"hostname": media.Listener.Addr().String()}}},
			}}
		}
		return peer.write(ctx, answer)
	})
	t.Cleanup(disconnect)
	tempDir = t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	return client, tempDir
}

// writeUploadFile writes size synthetic bytes, no two blocks alike, piece by
// piece and returns the file, at its start, with its SHA-256.
func writeUploadFile(t *testing.T, size int64) (*os.File, []byte) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "recording.bin"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	block := bytes.Repeat([]byte("synthetic media "), 1<<16)
	sum := sha256.New()
	for written := int64(0); written < size; written += int64(len(block)) {
		binary.BigEndian.PutUint64(block, uint64(written))
		if _, err := io.MultiWriter(f, sum).Write(block[:min(int64(len(block)), size-written)]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	return f, sum.Sum(nil)
}

func assertNoEncryptedCopy(t *testing.T, tempDir string) {
	t.Helper()
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary directory still holds %v", entries)
	}
}

func TestUploadStreamsLargeFileWithConstantMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a 1 GB file")
	}
	const size = 1_000_000_000
	received := filepath.Join(t.TempDir(), "received.enc")
	client, tempDir := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
		stored, err := os.Create(received)
		if err != nil {
			t.Error(err)
			return
		}
		defer stored.Close()
		sum := sha256.New()
		if _, err := io.Copy(io.MultiWriter(stored, sum), r.Body); err != nil {
			t.Error(err)
			return
		}
		if token := base64.URLEncoding.EncodeToString(sum.Sum(nil)); path.Base(r.URL.Path) != token {
			t.Errorf("server received content %s under token %s", token, path.Base(r.URL.Path))
		}
		_, _ = io.WriteString(w, `{"url":"https://media.example/file","direct_path":"/file"}`)
	})
	file, wantSum := writeUploadFile(t, size)

	var resp whatsmeow.UploadResponse
	var err error
	started := time.Now()
	peak := wa.PeakHeapDuring(func() {
		resp, err = client.UploadReader(t.Context(), file, whatsmeow.MediaDocument)
	})
	if err != nil {
		t.Fatalf("UploadReader: %v", err)
	}
	t.Logf("peak heap growth %.1f MiB for %d bytes in %s", float64(peak)/(1<<20), size, time.Since(started).Round(time.Millisecond))
	if peak >= 32<<20 {
		t.Errorf("peak heap growth = %d bytes, want < 32 MiB", peak)
	}
	if resp.FileLength != size || !bytes.Equal(resp.FileSHA256, wantSum) || resp.DirectPath != "/file" {
		t.Fatalf("response = %d bytes, sha %x, path %q; want %d bytes, sha %x", resp.FileLength, resp.FileSHA256, resp.DirectPath, size, wantSum)
	}
	n, sum, err := wa.DecryptUploadedFile(received, resp.MediaKey, whatsmeow.MediaDocument)
	if err != nil {
		t.Fatalf("decrypt what the server received: %v", err)
	}
	if n != size || !bytes.Equal(sum, wantSum) {
		t.Fatalf("server received %d bytes, sha %x; want %d bytes, sha %x", n, sum, size, wantSum)
	}
	assertNoEncryptedCopy(t, tempDir)
}

func TestNewsletterUploadSendsTheFileAsItIs(t *testing.T) {
	sums := make(chan []byte, 1)
	client, tempDir := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.New()
		if _, err := io.Copy(sum, r.Body); err != nil {
			t.Error(err)
		}
		sums <- sum.Sum(nil)
		_, _ = io.WriteString(w, `{"url":"https://media.example/file","direct_path":"/file","handle":"synthetic-handle"}`)
	})
	file, wantSum := writeUploadFile(t, 3<<20+5)

	resp, err := client.UploadNewsletterReader(t.Context(), file, whatsmeow.MediaDocument)
	if err != nil {
		t.Fatalf("UploadNewsletterReader: %v", err)
	}
	if got := <-sums; !bytes.Equal(got, wantSum) || !bytes.Equal(resp.FileSHA256, wantSum) {
		t.Fatalf("server received sha %x, response says %x, want %x", got, resp.FileSHA256, wantSum)
	}
	if resp.Handle != "synthetic-handle" || len(resp.MediaKey) != 0 {
		t.Fatalf("handle = %q, media key of %d bytes; want the server's handle and no key", resp.Handle, len(resp.MediaKey))
	}
	assertNoEncryptedCopy(t, tempDir)
}

func TestCutUploadLeavesNothingBehind(t *testing.T) {
	client, tempDir := uploadClient(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.CopyN(io.Discard, r.Body, 1<<20)
		panic(http.ErrAbortHandler)
	})
	file, _ := writeUploadFile(t, 32<<20)

	_, err := client.UploadReader(t.Context(), file, whatsmeow.MediaVideo)
	if err == nil {
		t.Fatal("a cut upload succeeded")
	}
	if strings.Contains(err.Error(), uploadTestAuth) || strings.Contains(err.Error(), "https://") {
		t.Fatalf("error names the authorized upload URL: %v", err)
	}
	assertNoEncryptedCopy(t, tempDir)
}

func TestCanceledUploadLeavesNothingBehind(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, tempDir := uploadClient(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.CopyN(io.Discard, r.Body, 1<<20)
		cancel()
		_, _ = io.Copy(io.Discard, r.Body)
	})
	file, _ := writeUploadFile(t, 32<<20)

	if _, err := client.UploadReader(ctx, file, whatsmeow.MediaVideo); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	assertNoEncryptedCopy(t, tempDir)
}
