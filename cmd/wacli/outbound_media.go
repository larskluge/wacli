package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/openclaw/wacli/internal/fsutil"
)

// minFreeDiskEnv names the space an upload must leave free on the volume of its
// temporary file, for a machine whose databases share that volume.
const minFreeDiskEnv = "WACLI_MIN_FREE_DISK"

// outboundMedia is a file open for sending. All that a send reads of it comes
// through the one handle whose type and size were checked, never from the path
// again, and never the whole file at once.
type outboundMedia struct {
	*os.File
	info os.FileInfo
}

func openOutboundMedia(path string, maxBytes int64) (*outboundMedia, error) {
	f, info, err := openRegularFileLimited(path, maxBytes, openWithinMediaRoots)
	if err != nil {
		return nil, err
	}
	return &outboundMedia{File: f, info: info}, nil
}

func (m *outboundMedia) size() int64 { return m.info.Size() }

// head returns the file's first bytes, at most n.
func (m *outboundMedia) head(n int) ([]byte, error) {
	buf := make([]byte, n)
	read, err := m.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:read], nil
}

// stream reads the file from its start for an upload, until ctx ends.
func (m *outboundMedia) stream(ctx context.Context) *mediaStream {
	return &mediaStream{SectionReader: io.NewSectionReader(m, 0, m.size()), ctx: ctx, media: m}
}

// mediaStream ends in an error when the file was written to since it was
// checked, so an upload of it fails before a message can name it.
type mediaStream struct {
	*io.SectionReader
	ctx   context.Context
	media *outboundMedia
}

func (s *mediaStream) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := s.SectionReader.Read(p)
	if !errors.Is(err, io.EOF) {
		return n, err
	}
	now, statErr := s.media.Stat()
	if statErr != nil {
		return n, statErr
	}
	if now.Size() != s.media.size() || !now.ModTime().Equal(s.media.info.ModTime()) {
		return n, fmt.Errorf("%s changed while it was being read", s.media.Name())
	}
	return n, err
}

// Close leaves the file open. It makes the stream the body of a channel's
// upload as it is, which can then be sent again from the start.
func (s *mediaStream) Close() error { return nil }

// checkUploadRoom refuses a file before anything of it is read when the volume
// of the temporary files cannot take its encrypted copy.
func checkUploadRoom(size int64) error {
	reserve, err := parseByteSize(os.Getenv(minFreeDiskEnv))
	if err != nil {
		return fmt.Errorf("%s: %w", minFreeDiskEnv, err)
	}
	dir := os.TempDir()
	free, err := fsutil.FreeSpace(dir)
	if err != nil {
		return fmt.Errorf("read the free disk space of %s: %w", dir, err)
	}
	if free-reserve < size {
		return fmt.Errorf("not enough disk space in %s to encrypt the file: %d bytes are free, the file needs %d and %d must stay free", dir, free, size, reserve)
	}
	return nil
}
