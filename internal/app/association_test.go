package app

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openclaw/wacli/internal/out"
	"github.com/openclaw/wacli/internal/store"
	"github.com/openclaw/wacli/internal/wa"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type syntheticUpload struct {
	id     string
	sender types.JID
	msg    *waE2E.Message
}

// syntheticAlbum is an album of a photo and a video, both sent again in HD, a
// photo with its HD copy outside the album, and links that do not hold.
func syntheticAlbum(chat, ann, bob types.JID) []syntheticUpload {
	link := func(kind waE2E.MessageAssociation_AssociationType, parent string, remote types.JID, place *int32) *waE2E.MessageContextInfo {
		return &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
			AssociationType: kind.Enum(), MessageIndex: place,
			ParentMessageKey: &waCommon.MessageKey{ID: proto.String(parent), RemoteJID: proto.String(remote.String()), Participant: proto.String(ann.String())},
		}}
	}
	image := func(info *waE2E.MessageContextInfo) *waE2E.Message {
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")}, MessageContextInfo: info}
	}
	video := func(info *waE2E.MessageContextInfo) *waE2E.Message {
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Mimetype: proto.String("video/mp4")}, MessageContextInfo: info}
	}
	again := func(inner *waE2E.Message, info *waE2E.MessageContextInfo) *waE2E.Message {
		return &waE2E.Message{AssociatedChildMessage: &waE2E.FutureProofMessage{Message: inner}, MessageContextInfo: info}
	}
	const (
		album   = waE2E.MessageAssociation_MEDIA_ALBUM
		hdImage = waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD
		hdVideo = waE2E.MessageAssociation_HD_VIDEO_DUAL_UPLOAD
		hevc    = waE2E.MessageAssociation_HEVC_VIDEO_DUAL_UPLOAD
	)
	elsewhere := types.NewJID("456", types.GroupServer)
	return []syntheticUpload{
		{"album", ann, &waE2E.Message{AlbumMessage: &waE2E.AlbumMessage{ExpectedImageCount: proto.Uint32(1), ExpectedVideoCount: proto.Uint32(2)}}},
		{"photo", ann, image(link(album, "album", chat, proto.Int32(0)))},
		{"video", ann, video(link(album, "album", chat, proto.Int32(1)))},
		{"video2", ann, video(link(album, "album", chat, nil))},
		{"photo-hd", ann, again(image(nil), link(hdImage, "photo", chat, nil))},
		{"video-hd", ann, again(video(nil), link(hdVideo, "video", chat, nil))},
		{"video2-hd", ann, again(video(nil), link(hevc, "video2", chat, nil))},
		{"single", ann, image(nil)},
		{"single-hd", ann, again(image(nil), link(hdImage, "single", chat, nil))},
		{"motion", ann, again(video(nil), link(waE2E.MessageAssociation_MOTION_PHOTO, "single", chat, nil))},
		{"itself", ann, image(link(album, "itself", chat, nil))},
		{"other-author", bob, again(image(nil), link(hdImage, "photo", chat, nil))},
		{"other-chat", ann, again(image(nil), link(hdImage, "photo", elsewhere, nil))},
		{"no-standard-copy", ann, again(image(nil), link(hdImage, "missing", chat, nil))},
	}
}

func TestAlbumAndHDLinksFromLiveAndHistory(t *testing.T) {
	want := map[string]string{
		"photo": `"MEDIA_ALBUM" "album" 0`, "video": `"MEDIA_ALBUM" "album" 1`, "video2": `"MEDIA_ALBUM" "album" <nil>`,
		"photo-hd": `"HD_IMAGE_DUAL_UPLOAD" "photo" <nil>`, "video-hd": `"HD_VIDEO_DUAL_UPLOAD" "video" <nil>`,
		"video2-hd": `"HEVC_VIDEO_DUAL_UPLOAD" "video2" <nil>`, "single-hd": `"HD_IMAGE_DUAL_UPLOAD" "single" <nil>`,
	}
	// The three fields as a JSON reader sees them, none of them for no link.
	fields := func(t *testing.T, v any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		kind, hasKind := got["AssociationType"]
		parent, hasParent := got["ParentMsgID"]
		place, hasPlace := got["AssociationIndex"]
		if !hasKind && !hasParent && !hasPlace {
			return ""
		}
		return fmt.Sprintf("%q %q %v", kind, parent, place)
	}
	chat := types.NewJID("123", types.GroupServer)
	ann, bob := types.NewJID("15550001111", types.DefaultUserServer), types.NewJID("15550002222", types.DefaultUserServer)
	at := time.Unix(1700000000, 0).UTC()
	for _, source := range []string{"live", "history"} {
		for _, order := range []string{"in order", "parts first"} {
			t.Run(source+" "+order, func(t *testing.T) {
				a := newTestApp(t)
				a.wa = newFakeWA()
				uploads := syntheticAlbum(chat, ann, bob)
				if order == "parts first" {
					slices.Reverse(uploads)
				}
				var parsed []wa.ParsedMessage
				var history []*waHistorySync.HistorySyncMsg
				for _, u := range uploads {
					if source == "live" {
						evt := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: u.sender, IsGroup: true}, ID: u.id, Timestamp: at}, Message: u.msg}
						a.handleLiveSyncMessage(t.Context(), SyncOptions{}, evt, new(atomic.Int64), func(string, string) {}, func(pm wa.ParsedMessage) { parsed = append(parsed, pm) })
						continue
					}
					web := &waWeb.WebMessageInfo{
						Key:              &waCommon.MessageKey{ID: proto.String(u.id), RemoteJID: proto.String(chat.String()), FromMe: proto.Bool(false), Participant: proto.String(u.sender.String())},
						Participant:      proto.String(u.sender.String()),
						MessageTimestamp: proto.Uint64(uint64(at.Unix())), Message: u.msg,
					}
					history = append(history, &waHistorySync.HistorySyncMsg{Message: web})
					parsed = append(parsed, wa.ParseHistoryMessage(chat.String(), web))
				}
				if source == "history" && !a.handleHistorySync(t.Context(), SyncOptions{}, &events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{
					ID: proto.String(chat.String()), Messages: history,
				}}}}, new(atomic.Int64), new(atomic.Int64), func(string, string) {}) {
					t.Fatal("history sync did not finish")
				}
				rows, err := a.db.ListMessages(store.ListMessagesParams{ChatJID: chat.String(), Limit: 100})
				if err != nil || len(rows) != len(uploads) || len(parsed) != len(uploads) {
					t.Fatalf("%d rows, %d webhooks for %d messages: %v", len(rows), len(parsed), len(uploads), err)
				}
				for _, row := range rows {
					if got := fields(t, row); got != want[row.MsgID] {
						t.Errorf("stored %s = %s, want %s", row.MsgID, got, want[row.MsgID])
					}
				}
				// Redelivery publishes what the archive resolves by now.
				for _, pm := range parsed {
					if got := fields(t, a.newSyncWebhookPayload(t.Context(), pm)); got != want[pm.ID] {
						t.Errorf("webhook %s = %s, want %s", pm.ID, got, want[pm.ID])
					}
				}
			})
		}
	}
}

// A link that is left out says so once for each kind and reason, without the
// message's words or identifiers.
func TestLinksLeftOutAreReportedByKindAlone(t *testing.T) {
	a := newTestApp(t)
	a.wa = newFakeWA()
	var log lockedBuffer
	a.opts.Events = out.NewEventWriter(&log, true)
	chat := types.NewJID("123", types.GroupServer)
	ann, bob := types.NewJID("15550001111", types.DefaultUserServer), types.NewJID("15550002222", types.DefaultUserServer)
	uploads := syntheticAlbum(chat, ann, bob)
	streamed := uploads[5]
	streamed.id = "streamed-hd"
	streamed.msg = proto.Clone(streamed.msg).(*waE2E.Message)
	streamed.msg.MessageContextInfo.MessageAssociation.AssociationType = waE2E.MessageAssociation_STREAMED_HD_VIDEO_DUAL_UPLOAD.Enum()
	for range 2 {
		for _, u := range append(uploads, streamed) {
			evt := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: u.sender, IsGroup: true}, ID: u.id, Timestamp: time.Unix(1700000000, 0)}, Message: u.msg}
			a.handleLiveSyncMessage(t.Context(), SyncOptions{}, evt, new(atomic.Int64), func(string, string) {}, func(wa.ParsedMessage) {})
		}
	}
	got := map[string]int{}
	for line := range strings.SplitSeq(strings.TrimSpace(log.buf.String()), "\n") {
		var event struct{ Data map[string]any }
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Data["code"] != "association_not_kept" {
			continue
		}
		reason := fmt.Sprint(event.Data["association"])
		got[reason]++
		if len(event.Data) != 3 || event.Data["message"] != "warning: left out the link of a media message to its album or standard copy: "+reason {
			t.Errorf("warning says more than the kind and the reason: %s", line)
		}
	}
	want := map[string]int{
		"MEDIA_ALBUM: names no other message":                   1,
		"HD_IMAGE_DUAL_UPLOAD: names another chat or author":    1,
		"STREAMED_HD_VIDEO_DUAL_UPLOAD: not a kind wacli reads": 1,
	}
	if !maps.Equal(got, want) {
		t.Errorf("warnings = %v, want %v", got, want)
	}
}
