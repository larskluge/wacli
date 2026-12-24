package wa

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"

	"go.mau.fi/whatsmeow"
)

// Hooks for the wa_test package, which drives the real App and the real SDK
// client together.

func RawClient(c *Client) *whatsmeow.Client { return c.client }

func PairedSessionStoreAt(t *testing.T, path string) { newPairedSessionStoreAt(t, path) }

// SetMediaTransport sends media through base, under the transport uploads use.
func SetMediaTransport(c *Client, base http.RoundTripper) {
	c.client.SetMediaHTTPClient(&http.Client{Transport: uploadTransport{base: base}})
}

func PeakHeapDuring(fn func()) uint64 { return peakHeapDuring(fn) }

// DecryptUploadedFile decrypts what a media server received, in place, and
// returns the length and SHA-256 of the plaintext.
func DecryptUploadedFile(path string, mediaKey []byte, mediaType whatsmeow.MediaType) (int64, []byte, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, nil, err
	}
	if info.Size() <= mediaHMACLength {
		return 0, nil, fmt.Errorf("received only %d bytes", info.Size())
	}
	iv, cipherKey, _ := directMediaKeys(mediaKey, mediaType)
	return decryptDirectMediaInPlace(context.Background(), f, info.Size()-mediaHMACLength, cipherKey, iv)
}
