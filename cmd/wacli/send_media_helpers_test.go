package main

import (
	"context"
	"io"
	"net"

	"github.com/openclaw/wacli/internal/out"
	"go.mau.fi/whatsmeow/types"
)

// sendFile and sendSticker run both halves of a media send in one attempt.
func sendFile(ctx context.Context, a mediaSendApp, to types.JID, filePath string, opts sendFileOptions) (sendFileOutcome, error) {
	media, err := uploadFile(ctx, a, to, filePath, opts)
	if err != nil {
		return sendFileOutcome{}, err
	}
	return media.send(ctx, a, to)
}

func sendSticker(ctx context.Context, a mediaSendApp, to types.JID, filePath string, opts sendStickerOptions) (sendFileOutcome, error) {
	media, err := uploadSticker(ctx, a, to, filePath, opts)
	if err != nil {
		return sendFileOutcome{}, err
	}
	return media.send(ctx, a, to)
}

// sendRequestedMedia runs both halves of a delegated media request.
func sendRequestedMedia(ctx context.Context, a requestedMediaApp, req sendDelegateRequest) (sendDelegateResponse, error) {
	send, err := uploadRequestedMedia(ctx, a, req, func(context.Context) error { return nil })
	if err != nil {
		return sendDelegateResponse{}, err
	}
	return send(ctx)
}

// requestedMediaFixture is newSendFileFixture's app as a sync process has it.
type requestedMediaFixture struct {
	*fakeSendFileApp
	storeDir string
}

func (a *requestedMediaFixture) StoreDir() string                                  { return a.storeDir }
func (a *requestedMediaFixture) Events() *out.EventWriter                          { return nil }
func (a *requestedMediaFixture) Connect(context.Context, bool, func(string)) error { return nil }

// readOutboundFile reads a file the way an upload does.
func readOutboundFile(path string, maxBytes int64) ([]byte, error) {
	file, err := openOutboundMedia(path, maxBytes)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file.stream(context.Background()))
}

// executeOnly serves every request with execute alone: a media request's upload
// is part of it, and no chat has a lane.
func executeOnly(s *sendDelegateServer, execute sendDelegateExecutor) *sendDelegateServer {
	s.execute = execute
	s.upload = func(_ context.Context, req sendDelegateRequest) (delegatedMessage, error) {
		return func(ctx context.Context) (sendDelegateResponse, error) { return execute(ctx, req) }, nil
	}
	s.chat = func(context.Context, sendDelegateRequest) string { return "" }
	return s
}

func startSendDelegateServerForStore(ctx context.Context, socketDir string, spacing sendSpacing, execute sendDelegateExecutor) (func(), error) {
	return executeOnly(newSendDelegateServer(spacing), execute).start(ctx, socketDir)
}

func handleSendDelegateConn(ctx context.Context, conn net.Conn, execute sendDelegateExecutor, sendSlot chan struct{}, pacer *sendPacer) {
	s := newSendDelegateServer(sendSpacing{})
	s.sendSlot, s.pacer = sendSlot, pacer
	executeOnly(s, execute).handle(ctx, conn)
}
