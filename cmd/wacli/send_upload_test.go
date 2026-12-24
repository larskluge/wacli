package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

const mebibyte = 1 << 20

// peakHeapDuring samples the heap while fn runs and returns its peak above the
// level measured just before.
func peakHeapDuring(fn func()) uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base, peak := ms.HeapInuse, ms.HeapInuse
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				runtime.ReadMemStats(&ms)
				peak = max(peak, ms.HeapInuse)
			}
		}
	}()
	fn()
	close(done)
	<-stopped
	return peak - base
}

// writePatternFile writes size bytes of a repeating pattern in pieces and
// returns their digest.
func writePatternFile(t *testing.T, path string, size int64) []byte {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	piece := make([]byte, 251*4096)
	for i := range piece {
		piece[i] = byte(i % 251)
	}
	hash := sha256.New()
	for left := size; left > 0; left -= int64(len(piece)) {
		piece = piece[:min(int64(len(piece)), left)]
		hash.Write(piece)
		if _, err := f.Write(piece); err != nil {
			t.Fatal(err)
		}
	}
	return hash.Sum(nil)
}

func TestSendFileStreamsLargeFileWithConstantMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("writes and hashes a 1 GB file")
	}
	const size = 1_000_000_000
	path := filepath.Join(t.TempDir(), "film.mov")
	want := writePatternFile(t, path, size)
	a, _, _ := newSendFileFixture(t)
	var err error
	peak := peakHeapDuring(func() {
		_, err = sendFile(context.Background(), a, types.NewJID("15550000001", types.DefaultUserServer), path, sendFileOptions{maxSize: size})
	})
	if err != nil {
		t.Fatalf("sendFile: %v", err)
	}
	video := a.wa.(*fakeSendFileWA).sent.GetVideoMessage()
	if video.GetFileLength() != size || !bytes.Equal(video.GetFileSHA256(), want) {
		t.Fatalf("uploaded %d bytes sha %x, want %d bytes sha %x", video.GetFileLength(), video.GetFileSHA256(), size, want)
	}
	t.Logf("peak heap growth for a 1 GB file: %.1f MiB", float64(peak)/mebibyte)
	if peak > 32*mebibyte {
		t.Fatalf("peak heap growth %.1f MiB: memory grows with the file", float64(peak)/mebibyte)
	}
}

// scriptedUploadWA is newSendFileFixture's WhatsApp with an upload of the test's
// own, and the lookups a delegated send makes first.
type scriptedUploadWA struct {
	delegatedVoiceWA
	mu      sync.Mutex
	uploads int
	upload  func(context.Context, io.Reader) error
	sendErr []error
	onSend  func(types.JID)
}

func (w *scriptedUploadWA) UploadReader(ctx context.Context, plaintext io.Reader, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	w.mu.Lock()
	w.uploads++
	w.mu.Unlock()
	if w.upload != nil {
		if err := w.upload(ctx, plaintext); err != nil {
			return whatsmeow.UploadResponse{}, err
		}
	}
	return w.fakeSendFileWA.UploadReader(ctx, plaintext, mediaType)
}

func (w *scriptedUploadWA) SendProtoMessage(ctx context.Context, to types.JID, msg *waProto.Message) (types.MessageID, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.sendErr) != 0 {
		err := w.sendErr[0]
		w.sendErr = w.sendErr[1:]
		return "", err
	}
	if w.onSend != nil {
		w.onSend(to)
	}
	return w.fakeSendFileWA.SendProtoMessage(ctx, to, msg)
}

func (w *scriptedUploadWA) Disconnect() {}

func newScriptedUploadFixture(t *testing.T) (*requestedMediaFixture, *scriptedUploadWA, string) {
	t.Helper()
	base, _, path := newSendFileFixture(t)
	wire := &scriptedUploadWA{delegatedVoiceWA: delegatedVoiceWA{base.wa.(*fakeSendFileWA)}}
	base.wa = wire
	return &requestedMediaFixture{fakeSendFileApp: base, storeDir: t.TempDir()}, wire, path
}

func TestOversizedFileIsRefusedBeforeItIsOpened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.bin")
	if err := os.WriteFile(path, []byte("0123456789A"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := openRegularFileLimited(path, 10, func(string) (*os.File, error) {
		t.Fatal("an oversized file was opened")
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "file too large (11 bytes); maximum size is 10 bytes") {
		t.Fatalf("error = %v, want the size and the limit", err)
	}

	a, wire, _ := newScriptedUploadFixture(t)
	if _, err := sendFile(t.Context(), a, types.NewJID("15550000001", types.DefaultUserServer), path, sendFileOptions{maxSize: 10}); err == nil {
		t.Fatal("an oversized file was sent")
	}
	if wire.uploads != 0 || wire.sent != nil {
		t.Fatalf("uploads=%d sent=%v, want neither", wire.uploads, wire.sent)
	}
}

func TestFileChangedDuringUploadIsNotSent(t *testing.T) {
	for name, change := range map[string]func(path string) error{
		"grown": func(path string) error {
			return os.WriteFile(path, []byte("hello, and more"), 0o600)
		},
		"cut": func(path string) error { return os.Truncate(path, 2) },
		"rewritten": func(path string) error {
			if err := os.WriteFile(path, []byte("jello"), 0o600); err != nil {
				return err
			}
			return os.Chtimes(path, time.Time{}, time.Now().Add(time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, wire, path := newScriptedUploadFixture(t)
			wire.upload = func(context.Context, io.Reader) error { return change(path) }
			_, err := sendFile(t.Context(), a, types.NewJID("15550000001", types.DefaultUserServer), path, sendFileOptions{})
			if err == nil || !strings.Contains(err.Error(), "changed while it was being read") {
				t.Fatalf("error = %v, want the change", err)
			}
			if wire.sent != nil {
				t.Fatalf("sent %v", wire.sent)
			}
		})
	}
}

func TestReplacedPathStillSendsTheCheckedFile(t *testing.T) {
	a, wire, path := newScriptedUploadFixture(t)
	wire.upload = func(context.Context, io.Reader) error {
		other := path + ".new"
		if err := os.WriteFile(other, []byte("another file"), 0o600); err != nil {
			return err
		}
		return os.Rename(other, path)
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not replace an open file")
	}
	if _, err := sendFile(t.Context(), a, types.NewJID("15550000001", types.DefaultUserServer), path, sendFileOptions{}); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256([]byte("hello"))
	if got := wire.sent.GetDocumentMessage(); !bytes.Equal(got.GetFileSHA256(), want[:]) {
		t.Fatalf("sent %d bytes, sha %x; want the file that was checked", got.GetFileLength(), got.GetFileSHA256())
	}
}

func TestUploadNeedsRoomForItsEncryptedCopy(t *testing.T) {
	a, wire, path := newScriptedUploadFixture(t)
	to := types.NewJID("15550000001", types.DefaultUserServer)
	for reserve, want := range map[string]string{
		"4000000000GB": "not enough disk space in " + os.TempDir(),
		"plenty":       minFreeDiskEnv + `: invalid byte size "plenty"`,
	} {
		t.Setenv(minFreeDiskEnv, reserve)
		if _, err := sendFile(t.Context(), a, to, path, sendFileOptions{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s kept free: error = %v, want %q", reserve, err, want)
		}
	}
	if wire.uploads != 0 {
		t.Fatalf("%d uploads began", wire.uploads)
	}
}

func TestInvalidImageIsRefusedBeforeUpload(t *testing.T) {
	a, wire, path := newScriptedUploadFixture(t)
	_, err := sendFile(t.Context(), a, types.NewJID("15550000001", types.DefaultUserServer), path, sendFileOptions{mediaAs: "image"})
	if err == nil || !strings.Contains(err.Error(), "invalid image data") || wire.uploads != 0 {
		t.Fatalf("error = %v after %d uploads, want a refusal before any", err, wire.uploads)
	}
}

func TestRetriedMessageDoesNotUploadItsFileAgain(t *testing.T) {
	a, wire, path := newScriptedUploadFixture(t)
	wire.sendErr = []error{whatsmeow.ErrIQTimedOut}
	to := types.NewJID("15550000001", types.DefaultUserServer)
	outcome, err := sendMedia(t.Context(), a, to, path, func(ctx context.Context) (uploadedMedia, error) {
		return uploadFile(ctx, a, to, path, sendFileOptions{})
	})
	if err != nil || outcome.id != "MSG1" || wire.uploads != 1 {
		t.Fatalf("outcome=%+v err=%v uploads=%d, want one upload and the message", outcome, err, wire.uploads)
	}
}

// delegateFixture is a sync process's delegate server over newScriptedUploadFixture.
// Texts are recorded like the media messages, in the order they are sent.
type delegateFixture struct {
	*sendDelegateServer
	wire *scriptedUploadWA
	path string
	sent chan string
}

func newDelegateFixture(t *testing.T) *delegateFixture {
	t.Helper()
	a, wire, path := newScriptedUploadFixture(t)
	f := &delegateFixture{sendDelegateServer: newSendDelegateServer(sendSpacing{}), wire: wire, path: path, sent: make(chan string, 16)}
	wire.onSend = func(to types.JID) { f.sent <- "file to " + to.User }
	f.execute = func(_ context.Context, req sendDelegateRequest) (sendDelegateResponse, error) {
		f.sent <- req.Kind + " to " + req.To
		return sendDelegateResponse{OK: true, Sent: true}, nil
	}
	f.uploadThrough(a)
	return f
}

// ask makes one request on a connection of its own.
func (f *delegateFixture) ask(t *testing.T, req sendDelegateRequest) (caller net.Conn, answer <-chan sendDelegateResponse) {
	t.Helper()
	server, caller := net.Pipe()
	t.Cleanup(func() { _ = caller.Close() })
	go f.handle(t.Context(), server)
	req.Version = sendDelegateVersion
	if req.TimeoutMS == 0 {
		req.TimeoutMS = 10_000
	}
	if err := json.NewEncoder(caller).Encode(req); err != nil {
		t.Fatal(err)
	}
	answers := make(chan sendDelegateResponse, 1)
	go func() {
		var resp sendDelegateResponse
		if err := json.NewDecoder(caller).Decode(&resp); err != nil {
			resp.Error = "no answer: " + err.Error()
		}
		answers <- resp
	}()
	return caller, answers
}

func (f *delegateFixture) file(to string) sendDelegateRequest {
	return sendDelegateRequest{Kind: "file", To: to, File: f.path}
}

func receive[T any](t *testing.T, what string, from <-chan T) T {
	t.Helper()
	select {
	case got := <-from:
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

// holdUploads has every upload report that it began and then wait.
func (f *delegateFixture) holdUploads(t *testing.T) (began <-chan struct{}, release func()) {
	t.Helper()
	starts, held := make(chan struct{}, 16), make(chan struct{})
	release = sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	f.wire.upload = func(ctx context.Context, _ io.Reader) error {
		starts <- struct{}{}
		select {
		case <-held:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return starts, release
}

func TestUploadInFlightHoldsUpItsOwnChatAlone(t *testing.T) {
	f := newDelegateFixture(t)
	began, release := f.holdUploads(t)
	const busy, other = "15550000001@s.whatsapp.net", "15550000002@s.whatsapp.net"

	_, file := f.ask(t, f.file(busy))
	receive(t, "upload", began)
	_, after := f.ask(t, sendDelegateRequest{Kind: "text", To: "+15550000001", Message: "after the file"})

	// Another chat's text and file, and what adds no message to this chat, pass.
	_, text := f.ask(t, sendDelegateRequest{Kind: "text", To: other, Message: "meanwhile"})
	if resp := receive(t, "answer to another chat's text", text); !resp.Sent {
		t.Fatalf("another chat's text = %+v", resp)
	}
	_, reaction := f.ask(t, sendDelegateRequest{Kind: "react", To: busy, ID: "ORIGINAL"})
	if resp := receive(t, "answer to a reaction", reaction); !resp.Sent {
		t.Fatalf("reaction = %+v", resp)
	}
	_, second := f.ask(t, f.file(other))
	receive(t, "another chat's upload", began)
	select {
	case resp := <-after:
		t.Fatalf("the text overtook the file sent before it in its chat: %+v", resp)
	case <-time.After(50 * time.Millisecond):
	}

	release()
	for what, answer := range map[string]<-chan sendDelegateResponse{"file": file, "text after it": after, "second file": second} {
		if resp := receive(t, "answer to the "+what, answer); !resp.Sent {
			t.Fatalf("%s = %+v", what, resp)
		}
	}
	close(f.sent)
	order := map[string][]string{}
	for sent := range f.sent {
		kind, to, _ := strings.Cut(sent, " to ")
		to = strings.Trim(strings.TrimSuffix(to, "@s.whatsapp.net"), "+")
		order[to] = append(order[to], kind)
	}
	if got := strings.Join(order["15550000001"], " "); got != "react file text" {
		t.Fatalf("the busy chat got %q, want the reaction, then the file before the text", got)
	}
	if got := strings.Join(order["15550000002"], " "); got != "text file" {
		t.Fatalf("the other chat got %q, want its text while files were uploading", got)
	}
	// A request leaves its lane just after its answer.
	lanes := func() int {
		f.chats.mu.Lock()
		defer f.chats.mu.Unlock()
		return len(f.chats.lanes)
	}
	for end := time.Now().Add(5 * time.Second); lanes() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d lanes left", lanes())
		}
	}
}

func TestChatHasOneLaneUnderItsPhoneNumberAndLID(t *testing.T) {
	a, wire, _ := newScriptedUploadFixture(t)
	wire.mappedChat = types.NewJID("15550000001", types.DefaultUserServer)
	want := wire.mappedChat.String()
	for _, to := range []string{want, "20001@lid", "+1 555 000 0001"} {
		if got := delegatedChat(t.Context(), a, sendDelegateRequest{Kind: "text", To: to}); got != want {
			t.Fatalf("chat of %s = %q, want %q", to, got, want)
		}
	}
	if got := delegatedChat(t.Context(), a, sendDelegateRequest{Kind: sendStatusKind, Message: "status"}); got != "status@broadcast" {
		t.Fatalf("chat of a status = %q", got)
	}
}

func TestUploadThatFailsSaysNothingWasSent(t *testing.T) {
	f := newDelegateFixture(t)
	f.wire.upload = func(context.Context, io.Reader) error { return errors.New("upload failed with status code 413") }
	_, answer := f.ask(t, f.file("15550000001@s.whatsapp.net"))
	resp := receive(t, "answer", answer)
	if resp.OK || resp.Error != "upload failed with status code 413; it was not sent" {
		t.Fatalf("answer = %+v", resp)
	}
	if len(f.sent) != 0 {
		t.Fatalf("sent %q", <-f.sent)
	}
}

func TestUploadPastTheRequestsTimeSaysNothingWasSent(t *testing.T) {
	f := newDelegateFixture(t)
	f.holdUploads(t)
	req := f.file("15550000001@s.whatsapp.net")
	req.TimeoutMS = 100
	_, answer := f.ask(t, req)
	resp := receive(t, "answer", answer)
	if resp.OK || resp.Error != "request timed out before its file was uploaded; it was not sent" {
		t.Fatalf("answer = %+v", resp)
	}
	if len(f.sent) != 0 {
		t.Fatalf("sent %q", <-f.sent)
	}
}

func TestCallerLeavingDuringUploadSendsNothing(t *testing.T) {
	f := newDelegateFixture(t)
	ended := make(chan error, 1)
	began, _ := f.holdUploads(t)
	hold := f.wire.upload
	f.wire.upload = func(ctx context.Context, r io.Reader) error {
		err := hold(ctx, r)
		ended <- err
		return err
	}
	const chat = "15550000001@s.whatsapp.net"
	caller, _ := f.ask(t, f.file(chat))
	receive(t, "upload", began)
	_ = caller.Close()
	if err := receive(t, "end of the upload", ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("upload ended with %v, want it canceled", err)
	}
	// The chat's next message goes out, and is the first.
	_, text := f.ask(t, sendDelegateRequest{Kind: "text", To: chat, Message: "next"})
	if resp := receive(t, "answer to the next text", text); !resp.Sent {
		t.Fatalf("next text = %+v", resp)
	}
	if got := receive(t, "message", f.sent); got != "text to "+chat {
		t.Fatalf("first message = %q, want the text alone", got)
	}
}

// 2 GB at 500 kB/s is 68 minutes: a request may ask for that and more, and
// neither its context nor its connection ends sooner.
func TestDelegatedUploadMayTakeHours(t *testing.T) {
	f := newDelegateFixture(t)
	deadlines := make(chan time.Time, 1)
	f.wire.upload = func(ctx context.Context, _ io.Reader) error {
		deadline, _ := ctx.Deadline()
		deadlines <- deadline
		return nil
	}
	// The attempt's own limit follows the size; this file's is hours too.
	if err := os.Truncate(f.path, 2_000_000_000); err != nil {
		t.Fatal(err)
	}
	const budget = 3 * time.Hour
	server, caller := net.Pipe()
	defer caller.Close()
	conn := &deadlineRecordingConn{Conn: server}
	started := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); f.handle(t.Context(), conn) }()
	req := f.file("15550000001@s.whatsapp.net")
	req.MaxSizeBytes = 1_000_000_000
	req.Version, req.TimeoutMS = sendDelegateVersion, budget.Milliseconds()
	resp := roundTripDelegate(t, caller, req)
	<-done
	if resp.OK || !strings.Contains(resp.Error, "file too large (2000000000 bytes); maximum size is 1000000000 bytes; it was not sent") {
		t.Fatalf("answer over max_size_bytes = %+v", resp)
	}
	if got := conn.deadlines[len(conn.deadlines)-1]; got.Before(started.Add(budget)) {
		t.Fatalf("connection ends at %s, before the request's %s are over", got, budget)
	}

	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	req.MaxSizeBytes = 2_000_000_000
	if _, err := runMediaUpload(ctx, nil, f.path, func(ctx context.Context) (uploadedMedia, error) {
		return uploadedMedia{}, f.wire.upload(ctx, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if got := <-deadlines; got.Before(started.Add(budget)) {
		t.Fatalf("upload ends at %s, before the request's %s are over", got, budget)
	}
}

func TestLargeUploadsLeaveRoomForSmallOnes(t *testing.T) {
	small, large := filepath.Join(t.TempDir(), "photo.jpg"), filepath.Join(t.TempDir(), "film.mov")
	for path, size := range map[string]int64{small: 1, large: maxSendFileSize + 1} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
	slots := newUploadSlots()
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	take := func(path string, n int) (release func()) {
		t.Helper()
		for range n {
			var err error
			if release, err = slots.take(t.Context(), path); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := slots.take(expired, path); err == nil {
			t.Fatalf("more than %d uploads of %s at once", n, filepath.Base(path))
		}
		return release
	}
	release := take(large, maxLargeUploads)
	take(small, maxSmallUploads)
	release()
	take(large, 1)
}

func TestUploadReconnectsOnlyBetweenSends(t *testing.T) {
	s := newSendDelegateServer(sendSpacing{})
	<-s.sendSlot // a message is on its way
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	reconnects := 0
	reconnect := s.betweenSends(func(context.Context) error { reconnects++; return nil })
	if err := reconnect(ctx); !errors.Is(err, context.DeadlineExceeded) || reconnects != 0 {
		t.Fatalf("reconnect = %v, ran %d times while a message was on its way", err, reconnects)
	}
	s.sendSlot <- struct{}{}
	if err := reconnect(t.Context()); err != nil || reconnects != 1 || len(s.sendSlot) != 1 {
		t.Fatalf("reconnect = %v, ran %d times, %d slots free", err, reconnects, len(s.sendSlot))
	}
}
