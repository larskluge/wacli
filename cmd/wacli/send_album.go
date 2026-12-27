package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"

	"github.com/openclaw/wacli/internal/wa"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// sendAlbum names the album a photo or video is sent as a part of. The caller
// chooses the ID and names the same album for every part, so that a request
// made again, or made after a restart, still means that album.
type sendAlbum struct {
	ID     string `json:"id"`
	Images int64  `json:"images"`
	Videos int64  `json:"videos"`
}

// albumIDFormat is the format of the message IDs whatsmeow makes: the album's ID
// is that of its own message.
var albumIDFormat = regexp.MustCompile(`^` + whatsmeow.WebMessageIDPrefix + `[0-9A-F]{18}$`)

// validateAlbum refuses a request that names an album it cannot be a part of, or
// names it wrongly; one without an album passes. Like validateAccountChange it
// runs before the request queues.
func validateAlbum(req sendDelegateRequest) error {
	album := req.Album
	if album == nil {
		return nil
	}
	refuse := func(format string, args ...any) error {
		return withFate(fmt.Errorf(format+"; it was not sent", args...))
	}
	switch {
	case req.Kind != "file":
		return refuse("kind %q cannot be part of an album, only a photo or video of kind \"file\"", req.Kind)
	case !albumIDFormat.MatchString(album.ID):
		return refuse("album.id must be %s and 18 upper-case hexadecimal digits", whatsmeow.WebMessageIDPrefix)
	case min(album.Images, album.Videos) < 0, max(album.Images, album.Videos) > math.MaxUint32, album.Images+album.Videos < 2:
		return refuse("album.images and album.videos must be counts of up to %d, two or more in all, got %d and %d", uint32(math.MaxUint32), album.Images, album.Videos)
	}
	return nil
}

// checkAlbumPart refuses what WhatsApp does not show in an album.
func checkAlbumPart(to types.JID, mediaType string) error {
	switch {
	case to.Server == types.NewsletterServer:
		return fmt.Errorf("albums are not supported for channels")
	case to == types.StatusBroadcastJID:
		return fmt.Errorf("albums are not supported for status")
	case mediaType != "image" && mediaType != "video":
		return fmt.Errorf("a file sent as %s cannot be part of an album, only a photo or video", mediaType)
	}
	return nil
}

// link ties a part's message to the album's own message in the chat.
func (album *sendAlbum) link(chat types.JID) *waE2E.MessageContextInfo {
	return &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
		AssociationType: waE2E.MessageAssociation_MEDIA_ALBUM.Enum(),
		ParentMessageKey: &waCommon.MessageKey{
			RemoteJID: proto.String(chat.String()),
			FromMe:    proto.Bool(true),
			ID:        proto.String(album.ID),
		},
	}}
}

// announceAlbum sends the album's own message, which comes before its parts,
// unless local history says it has gone. One whose answer was lost goes again
// under the same ID, so WhatsApp can tell the repeat. err means that the part
// has not been sent, whatever became of the album's message; storeErr that the
// message went out and local history lacks it.
func announceAlbum(ctx context.Context, a mediaSessionApp, to types.JID, album *sendAlbum) (storeErr, err error) {
	chat := canonicalOutboundChat(ctx, a.WA(), to)
	stored, err := a.DB().GetMessage(chat.String(), album.ID)
	if err == nil && stored.FromMe {
		return nil, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, withFate(fmt.Errorf("look up the album's own message: %w; it was not sent", err))
	}

	msg := &waE2E.AlbumMessage{
		ExpectedImageCount: proto.Uint32(uint32(album.Images)),
		ExpectedVideoCount: proto.Uint32(uint32(album.Videos)),
	}
	storeErr, err = runSendOperation(ctx, reconnectForSend(a), func(ctx context.Context) (error, error) {
		if err := a.WA().SendProtoMessageWithID(ctx, to, &waE2E.Message{AlbumMessage: msg}, album.ID); err != nil {
			return nil, err
		}
		return persistOutboundTextWith(ctx, a.DB(), a.WA(), chat, album.ID, wa.AlbumText(msg), time.Now().UTC()), nil
	})
	if err == nil {
		// The time may have run out with the answer: the part must not start then.
		err = ctx.Err()
	}
	if err != nil {
		return nil, withFate(fmt.Errorf("send the album's own message before the file: %w; it was not sent", err))
	}
	if storeErr != nil {
		storeErr = fmt.Errorf("the album's own message: %w", storeErr)
	}
	return storeErr, nil
}
