package wa

import (
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestMediaAssociation(t *testing.T) {
	const chat = "123@s.whatsapp.net"
	image := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}
	video := &waE2E.Message{VideoMessage: &waE2E.VideoMessage{}}
	gif := &waE2E.Message{VideoMessage: &waE2E.VideoMessage{GifPlayback: proto.Bool(true)}}
	document := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{}}
	for _, tc := range []struct {
		name   string
		kind   waE2E.MessageAssociation_AssociationType
		media  *waE2E.Message
		parent string
		remote string
		index  *int32
		want   string // the kind kept
		place  *int32
		unread string
	}{
		{name: "HD image", kind: waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, media: image, parent: "standard", remote: chat, want: "HD_IMAGE_DUAL_UPLOAD"},
		{name: "HD video", kind: waE2E.MessageAssociation_HD_VIDEO_DUAL_UPLOAD, media: video, parent: "standard", want: "HD_VIDEO_DUAL_UPLOAD"},
		{name: "HD video as HEVC", kind: waE2E.MessageAssociation_HEVC_VIDEO_DUAL_UPLOAD, media: video, parent: "standard", want: "HEVC_VIDEO_DUAL_UPLOAD"},
		{name: "album image", kind: waE2E.MessageAssociation_MEDIA_ALBUM, media: image, parent: "album", remote: chat, index: proto.Int32(2), want: "MEDIA_ALBUM", place: proto.Int32(2)},
		{name: "first in an album", kind: waE2E.MessageAssociation_MEDIA_ALBUM, media: video, parent: "album", index: proto.Int32(0), want: "MEDIA_ALBUM", place: proto.Int32(0)},
		{name: "album without places", kind: waE2E.MessageAssociation_MEDIA_ALBUM, media: gif, parent: "album", want: "MEDIA_ALBUM"},
		{name: "place outside an album", kind: waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, media: image, parent: "standard", index: proto.Int32(1), want: "HD_IMAGE_DUAL_UPLOAD"},
		{name: "wrong media", kind: waE2E.MessageAssociation_HD_VIDEO_DUAL_UPLOAD, media: image, parent: "standard", unread: "HD_VIDEO_DUAL_UPLOAD: on image"},
		{name: "document in an album", kind: waE2E.MessageAssociation_MEDIA_ALBUM, media: document, parent: "album", unread: "MEDIA_ALBUM: on document"},
		{name: "names itself", kind: waE2E.MessageAssociation_MEDIA_ALBUM, media: image, parent: "child", unread: "MEDIA_ALBUM: names no other message"},
		{name: "names nothing", kind: waE2E.MessageAssociation_HEVC_VIDEO_DUAL_UPLOAD, media: video, unread: "HEVC_VIDEO_DUAL_UPLOAD: names no other message"},
		{name: "motion photo", kind: waE2E.MessageAssociation_MOTION_PHOTO, media: video, parent: "still"},
		{name: "another second upload", kind: waE2E.MessageAssociation_AV1_VIDEO_DUAL_UPLOAD, media: video, parent: "standard", unread: "AV1_VIDEO_DUAL_UPLOAD: not a kind wacli reads"},
		{name: "a kind newer than the protocol", kind: 9999, media: video, parent: "standard", unread: "9999: not a kind wacli reads"},
		{name: "no media", kind: waE2E.MessageAssociation_MEDIA_ALBUM, media: &waE2E.Message{Conversation: proto.String("text")}, parent: "album"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
				AssociationType:  tc.kind.Enum(),
				ParentMessageKey: &waCommon.MessageKey{ID: proto.String(tc.parent), RemoteJID: proto.String(tc.remote)},
				MessageIndex:     tc.index,
			}}
			plain := proto.Clone(tc.media).(*waE2E.Message)
			plain.MessageContextInfo = info
			for shape, msg := range map[string]*waE2E.Message{
				"plain":   plain,
				"wrapped": {MessageContextInfo: info, AssociatedChildMessage: &waE2E.FutureProofMessage{Message: tc.media}},
			} {
				live := liveEvent(msg)
				live.Info.ID = "child"
				history := &waProto.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String("child")}, Message: msg}
				for source, pm := range map[string]ParsedMessage{"live": ParseLiveMessage(live), "history": ParseHistoryMessage(chat, history)} {
					parent := tc.parent
					if tc.want == "" {
						parent = ""
					}
					if pm.ParentMsgID != parent || pm.AssociationType != tc.want || pm.UnreadAssociation != tc.unread {
						t.Errorf("%s %s: parent %q, kind %q, unread %q", shape, source, pm.ParentMsgID, pm.AssociationType, pm.UnreadAssociation)
					}
					if (pm.AssociationIndex == nil) != (tc.place == nil) || (tc.place != nil && *pm.AssociationIndex != *tc.place) {
						t.Errorf("%s %s: place %v, want %v", shape, source, pm.AssociationIndex, tc.place)
					}
				}
			}
		})
	}
}

// The second upload of an album part arrives in an envelope of its own. Its
// link to the standard copy is the one kept, whatever the inner message says.
func TestSecondUploadOfAnAlbumPartNamesItsStandardCopy(t *testing.T) {
	association := func(kind waE2E.MessageAssociation_AssociationType, parent string) *waE2E.MessageContextInfo {
		return &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
			AssociationType: kind.Enum(), ParentMessageKey: &waCommon.MessageKey{ID: proto.String(parent)}, MessageIndex: proto.Int32(1),
		}}
	}
	pm := ParseLiveMessage(liveEvent(&waE2E.Message{
		MessageContextInfo: association(waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, "standard"),
		AssociatedChildMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{}, MessageContextInfo: association(waE2E.MessageAssociation_MEDIA_ALBUM, "album"),
		}},
	}))
	if pm.ParentMsgID != "standard" || pm.AssociationType != "HD_IMAGE_DUAL_UPLOAD" || pm.AssociationIndex != nil {
		t.Errorf("parent %q, kind %q, place %v", pm.ParentMsgID, pm.AssociationType, pm.AssociationIndex)
	}
}
