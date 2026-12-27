package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openclaw/wacli/internal/store"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

const (
	albumChat = "15550000001@s.whatsapp.net"
	albumID   = "3EB00123456789ABCDEF01"
)

// wireMessage is a message handed to WhatsApp, under the ID it went with.
type wireMessage struct {
	id  string
	to  string
	msg *waE2E.Message
}

// albumWA keeps every message in order. fail, when set, ends an attempt after
// the message was handed over, as a refusal or a lost answer does.
type albumWA struct {
	*scriptedUploadWA
	// An attempt whose request ran out can still be on its way.
	attemptsMu sync.Mutex
	attempts   []wireMessage
	fail       func(context.Context, *waE2E.Message) error
}

func (w *albumWA) SendProtoMessage(ctx context.Context, to types.JID, msg *waE2E.Message) (types.MessageID, error) {
	id := types.MessageID(fmt.Sprintf("PART%d", len(w.sentMessages())))
	return id, w.SendProtoMessageWithID(ctx, to, msg, id)
}

func (w *albumWA) SendProtoMessageWithID(ctx context.Context, to types.JID, msg *waE2E.Message, id types.MessageID) error {
	w.attemptsMu.Lock()
	w.attempts = append(w.attempts, wireMessage{id: string(id), to: to.String(), msg: msg})
	w.attemptsMu.Unlock()
	if w.fail != nil {
		return w.fail(ctx, msg)
	}
	return nil
}

// sentMessages are the messages handed to WhatsApp so far, in order.
func (w *albumWA) sentMessages() []wireMessage {
	w.attemptsMu.Lock()
	defer w.attemptsMu.Unlock()
	return slices.Clone(w.attempts)
}

// albumFixture is a sync process on the store in dir, which a second one can
// open again.
type albumFixture struct {
	*sendDelegateServer
	wire *albumWA
	db   *store.DB
	dir  string
}

func newAlbumFixture(t *testing.T, dir string) *albumFixture {
	t.Helper()
	db, err := store.Open(filepath.Join(dir, "wacli.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	wire := &albumWA{scriptedUploadWA: &scriptedUploadWA{delegatedVoiceWA: delegatedVoiceWA{&fakeSendFileWA{}}}}
	f := &albumFixture{sendDelegateServer: newSendDelegateServer(sendSpacing{}), wire: wire, db: db, dir: dir}
	f.uploadThrough(&requestedMediaFixture{fakeSendFileApp: &fakeSendFileApp{wa: wire, db: db}, storeDir: dir})
	return f
}

// ask makes one request as a program does, in JSON, and reads its answer.
func (f *albumFixture) ask(t *testing.T, req map[string]any) sendDelegateResponse {
	t.Helper()
	server, caller := net.Pipe()
	defer caller.Close()
	go f.handle(t.Context(), server)
	body := map[string]any{"version": sendDelegateVersion, "to": albumChat, "timeout_ms": 10_000}
	for key, value := range req {
		body[key] = value
	}
	if err := json.NewEncoder(caller).Encode(body); err != nil {
		t.Fatal(err)
	}
	var resp sendDelegateResponse
	if err := json.NewDecoder(caller).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func (f *albumFixture) mustSend(t *testing.T, req map[string]any) string {
	t.Helper()
	resp := f.ask(t, req)
	if !resp.OK || !resp.Sent || resp.StoreWarning != "" {
		t.Fatalf("answer = %+v", resp)
	}
	return resp.ID
}

// file writes a file of the kind its name says.
func (f *albumFixture) file(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if filepath.Ext(name) == ".png" {
		err = png.Encode(file, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	} else {
		_, err = file.WriteString("made up " + name)
	}
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func album(images, videos int) map[string]any {
	return map[string]any{"id": albumID, "images": images, "videos": videos}
}

func (f *albumFixture) part(t *testing.T, name string, of map[string]any) map[string]any {
	t.Helper()
	return map[string]any{"kind": "file", "file": f.file(t, name), "album": of}
}

// lines are the album messages among the attempts, and parts the others.
func (w *albumWA) split() (lines, parts []wireMessage) {
	for _, m := range w.sentMessages() {
		if m.msg.GetAlbumMessage() != nil {
			lines = append(lines, m)
		} else {
			parts = append(parts, m)
		}
	}
	return lines, parts
}

func checkAlbumLink(t *testing.T, m wireMessage) {
	t.Helper()
	link := m.msg.GetMessageContextInfo().GetMessageAssociation()
	key := link.GetParentMessageKey()
	if link.GetAssociationType() != waE2E.MessageAssociation_MEDIA_ALBUM || link.MessageIndex != nil ||
		key.GetID() != albumID || key.GetRemoteJID() != albumChat || !key.GetFromMe() || key.Participant != nil {
		t.Fatalf("link of %s = %v", m.id, link)
	}
}

func TestAlbumIsOneLineAndItsPartsInOrder(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	const quoted = "3EB0AAAAAAAAAAAAAAAAAA"
	if err := f.db.UpsertChat(albumChat, "dm", "Ann", time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpsertMessage(store.UpsertMessageParams{ChatJID: albumChat, MsgID: quoted, SenderJID: albumChat, Timestamp: time.Unix(100, 0), Text: "Any pictures?"}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, name := range []string{"one.png", "two.png", "three.png"} {
		req := f.part(t, name, album(3, 0))
		if i == 0 {
			req["caption"], req["reply_to"] = "The harbor", quoted
		}
		ids = append(ids, f.mustSend(t, req))
	}

	sent := f.wire.sentMessages()
	if len(sent) != 4 {
		t.Fatalf("sent %d messages, want the line and three parts", len(sent))
	}
	line := sent[0]
	if got := line.msg.GetAlbumMessage(); line.id != albumID || line.to != albumChat || got == nil ||
		got.ExpectedImageCount == nil || got.GetExpectedImageCount() != 3 || got.ExpectedVideoCount == nil || got.GetExpectedVideoCount() != 0 || got.ContextInfo != nil {
		t.Fatalf("line = %+v", line)
	}
	for i, part := range sent[1:] {
		checkAlbumLink(t, part)
		picture := part.msg.GetImageMessage()
		caption, quote := "", ""
		if i == 0 {
			caption, quote = "The harbor", quoted
		}
		if picture == nil || part.id != ids[i] || picture.GetCaption() != caption || picture.GetContextInfo().GetStanzaID() != quote {
			t.Fatalf("part %d = %+v, want caption %q and quote %q", i, part, caption, quote)
		}
	}
}

func TestAlbumCountsPhotosAndVideosApart(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	for _, name := range []string{"one.png", "clip.mp4", "two.png"} {
		f.mustSend(t, f.part(t, name, album(2, 1)))
	}
	lines, parts := f.wire.split()
	if len(lines) != 1 || lines[0].msg.GetAlbumMessage().GetExpectedImageCount() != 2 || lines[0].msg.GetAlbumMessage().GetExpectedVideoCount() != 1 {
		t.Fatalf("lines = %+v, want one of 2 images and 1 video", lines)
	}
	if len(parts) != 3 || parts[1].msg.GetVideoMessage() == nil {
		t.Fatalf("parts = %+v", parts)
	}
	for _, part := range parts {
		checkAlbumLink(t, part)
	}
	if row, err := f.db.GetMessage(albumChat, albumID); err != nil || row.Text != "[Album: 2 images, 1 videos]" {
		t.Fatalf("stored line = %q, %v", row.Text, err)
	}
}

func TestFailedUploadSendsNoAlbumLine(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	req := f.part(t, "one.png", album(2, 0))
	if err := os.Truncate(req["file"].(string), 20); err != nil {
		t.Fatal(err)
	}
	if resp := f.ask(t, req); resp.OK || !strings.HasSuffix(resp.Error, "; it was not sent") {
		t.Fatalf("answer = %+v", resp)
	}
	if sent := f.wire.sentMessages(); len(sent) != 0 {
		t.Fatalf("sent %+v", sent)
	}
}

// lostAnswer is what whatsmeow gives for a message whose connection dropped
// before WhatsApp answered.
func lostAnswer() error { return &whatsmeow.DisconnectedError{Action: "message send"} }

// Whatever becomes of the line, its part has not left: the answer says so, and
// never that it may have.
func TestAlbumLineThatFailsSendsNoPart(t *testing.T) {
	wait := func(ctx context.Context, _ *waE2E.Message) error { <-ctx.Done(); return ctx.Err() }
	for name, tc := range map[string]struct {
		fail      func(context.Context, *waE2E.Message) error
		timeoutMS int
	}{
		"refused":     {fail: func(context.Context, *waE2E.Message) error { return errors.New("server returned error 479") }},
		"answer lost": {fail: func(context.Context, *waE2E.Message) error { return lostAnswer() }},
		"no answer by whatsmeow's clock": {fail: func(context.Context, *waE2E.Message) error {
			return whatsmeow.ErrMessageTimedOut
		}},
		"at the deadline": {fail: wait, timeoutMS: 300},
		// Its answer comes as the request's time runs out.
		"sent too late": {fail: func(ctx context.Context, _ *waE2E.Message) error { <-ctx.Done(); return nil }, timeoutMS: 300},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAlbumFixture(t, t.TempDir())
			f.wire.fail = tc.fail
			req := f.part(t, "one.png", album(2, 0))
			if tc.timeoutMS != 0 {
				req["timeout_ms"] = tc.timeoutMS
			}
			resp := f.ask(t, req)
			if resp.OK || resp.Sent || !strings.Contains(resp.Error, "it was not sent") || strings.Contains(resp.Error, "may still have gone through") {
				t.Fatalf("answer = %+v", resp)
			}
			if lines, parts := f.wire.split(); len(lines) != 1 || len(parts) != 0 {
				t.Fatalf("%d lines and %d parts were sent, want the line alone", len(lines), len(parts))
			}
		})
	}
}

// expiredContext is a context whose time ran out before its timer said so.
type expiredContext struct{ context.Context }

func (expiredContext) Err() error { return context.DeadlineExceeded }

// The line can go through in the last moment of a request. Its part must not
// start then, or the answer would say that it may have gone.
func TestAlbumLineInTheLastMomentLeavesItsPart(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	a := &requestedMediaFixture{fakeSendFileApp: &fakeSendFileApp{wa: f.wire, db: f.db}, storeDir: f.dir}
	to := types.NewJID("15550000001", types.DefaultUserServer)
	_, err := announceAlbum(expiredContext{t.Context()}, a, to, &sendAlbum{ID: albumID, Images: 2})
	if err == nil || !strings.HasSuffix(err.Error(), "it was not sent") {
		t.Fatalf("error = %v, want the part held back", err)
	}
	if row, err := f.db.GetMessage(albumChat, albumID); err != nil || !row.FromMe || len(f.wire.sentMessages()) != 1 {
		t.Fatalf("stored line = %+v, %v, after %d messages", row, err, len(f.wire.sentMessages()))
	}
}

func TestAlbumLineIsNotSentTwice(t *testing.T) {
	dir := t.TempDir()
	f := newAlbumFixture(t, dir)
	refuseParts := func(_ context.Context, msg *waE2E.Message) error {
		if msg.GetAlbumMessage() == nil {
			return errors.New("server returned error 479")
		}
		return nil
	}
	f.wire.fail = refuseParts
	req := f.part(t, "one.png", album(2, 0))
	for range 2 {
		if resp := f.ask(t, req); resp.OK || !strings.Contains(resp.Error, "server returned error 479") {
			t.Fatalf("answer = %+v", resp)
		}
	}
	if lines, parts := f.wire.split(); len(lines) != 1 || len(parts) != 2 {
		t.Fatalf("%d lines and %d parts, want one line for both attempts", len(lines), len(parts))
	}

	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := newAlbumFixture(t, dir)
	restarted.mustSend(t, req)
	lines, parts := restarted.wire.split()
	if len(lines) != 0 || len(parts) != 1 {
		t.Fatalf("after a restart: %d lines and %d parts, want the part alone", len(lines), len(parts))
	}
	checkAlbumLink(t, parts[0])
}

// The line goes to the address the request names and is stored, and found again,
// under the phone number the store knows for it.
func TestAlbumLineIsFoundUnderItsChatsPhoneNumber(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	const lid = "20001@lid"
	f.wire.mappedChat = types.NewJID("15550000001", types.DefaultUserServer)
	for _, name := range []string{"one.png", "two.png"} {
		req := f.part(t, name, album(2, 0))
		req["to"] = lid
		f.mustSend(t, req)
	}
	lines, parts := f.wire.split()
	if len(lines) != 1 || lines[0].to != lid || len(parts) != 2 {
		t.Fatalf("lines = %+v, parts = %+v, want one line to the LID", lines, parts)
	}
	for _, part := range parts {
		if key := part.msg.GetMessageContextInfo().GetMessageAssociation().GetParentMessageKey(); key.GetRemoteJID() != lid {
			t.Fatalf("parent = %v, want it in the chat the part goes to", key)
		}
		if row, err := f.db.GetMessage(albumChat, part.id); err != nil || row.ParentMsgID != albumID {
			t.Fatalf("stored part = %+v, %v", row, err)
		}
	}
}

func TestAlbumLineWithALostAnswerIsRepeatedUnderItsID(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	f.wire.fail = func(context.Context, *waE2E.Message) error { return lostAnswer() }
	req := f.part(t, "one.png", album(2, 0))
	if resp := f.ask(t, req); resp.OK {
		t.Fatalf("answer = %+v", resp)
	}
	f.wire.fail = nil
	f.mustSend(t, req)
	lines, parts := f.wire.split()
	if len(lines) != 2 || lines[0].id != albumID || lines[1].id != albumID || len(parts) != 1 {
		t.Fatalf("lines = %+v, parts = %+v, want the line twice under one ID, then the part", lines, parts)
	}
}

func TestAlbumPartWithALostAnswerMayHaveGone(t *testing.T) {
	for name, tc := range map[string]struct {
		lost      func(context.Context) error
		timeoutMS int
	}{
		"connection dropped": {lost: func(context.Context) error { return lostAnswer() }, timeoutMS: 10_000},
		"at the deadline":    {lost: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, timeoutMS: 300},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAlbumFixture(t, t.TempDir())
			f.wire.fail = func(ctx context.Context, msg *waE2E.Message) error {
				if msg.GetAlbumMessage() != nil {
					return nil
				}
				return tc.lost(ctx)
			}
			req := f.part(t, "one.png", album(2, 0))
			req["timeout_ms"] = tc.timeoutMS
			resp := f.ask(t, req)
			if resp.OK || !strings.Contains(resp.Error, "may still have gone through") || strings.Contains(resp.Error, "it was not sent") {
				t.Fatalf("answer = %+v", resp)
			}
			if lines, parts := f.wire.split(); len(lines) != 1 || len(parts) != 1 {
				t.Fatalf("%d lines and %d parts, want each once", len(lines), len(parts))
			}
		})
	}
}

func TestAlbumRequestIsRefusedBeforeItsUpload(t *testing.T) {
	photo := func(change map[string]any) map[string]any {
		req := map[string]any{"kind": "file", "file": "photo.png", "album": album(2, 0)}
		for key, value := range change {
			req[key] = value
		}
		return req
	}
	id := func(id string) map[string]any {
		return photo(map[string]any{"album": map[string]any{"id": id, "images": 2, "videos": 0}})
	}
	for name, tc := range map[string]struct {
		req  map[string]any
		want string
	}{
		"no id":             {id(""), "album.id"},
		"short id":          {id(albumID[:21]), "album.id"},
		"long id":           {id(albumID + "0"), "album.id"},
		"lower-case id":     {id(strings.ToLower(albumID)), "album.id"},
		"another prefix":    {id("3AB00123456789ABCDEF01"), "album.id"},
		"id with new line":  {id(albumID + "\n"), "album.id"},
		"one picture":       {photo(map[string]any{"album": album(1, 0)}), "album.images"},
		"no counts":         {photo(map[string]any{"album": map[string]any{"id": albumID}}), "album.images"},
		"negative count":    {photo(map[string]any{"album": album(3, -1)}), "album.images"},
		"count too large":   {photo(map[string]any{"album": album(1<<32, 0)}), "album.images"},
		"document":          {photo(map[string]any{"file": "list.txt"}), "document"},
		"photo as document": {photo(map[string]any{"as": "document"}), "document"},
		"sound":             {photo(map[string]any{"file": "song.mp3"}), "audio"},
		"voice note":        {photo(map[string]any{"file": "note.ogg", "ptt": true}), "audio"},
		"voice kind":        {photo(map[string]any{"kind": "voice", "file": "note.ogg"}), `kind "voice"`},
		"sticker":           {photo(map[string]any{"kind": "sticker"}), `kind "sticker"`},
		"channel":           {photo(map[string]any{"to": "120363000000000001@newsletter"}), "channel"},
		"status kind":       {photo(map[string]any{"kind": "status"}), `kind "status"`},
		"status recipient":  {photo(map[string]any{"to": "status@broadcast"}), "status"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAlbumFixture(t, t.TempDir())
			req := tc.req
			req["file"] = f.file(t, req["file"].(string))
			resp := f.ask(t, req)
			if resp.OK || !strings.Contains(resp.Error, tc.want) || !strings.HasSuffix(resp.Error, "it was not sent") {
				t.Fatalf("answer = %+v, want a refusal that names %q", resp, tc.want)
			}
			if f.wire.uploads != 0 || len(f.wire.sentMessages()) != 0 {
				t.Fatalf("%d uploads and %d messages, want none", f.wire.uploads, len(f.wire.sentMessages()))
			}
		})
	}
}

func TestMessageJSONCarriesASentAlbum(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	photo := f.mustSend(t, f.part(t, "one.png", album(1, 1)))
	video := f.mustSend(t, f.part(t, "clip.mp4", album(1, 1)))
	alone := f.mustSend(t, map[string]any{"kind": "file", "file": f.file(t, "alone.png")})
	if sent := f.wire.sentMessages(); len(sent) != 4 || sent[3].msg.MessageContextInfo != nil {
		t.Fatalf("sent %+v, want the album's three messages and a photo without a link", sent)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Data struct {
			Messages []map[string]any `json:"messages"`
		} `json:"data"`
	}
	output := captureRootStdout(t, func() {
		if err := execute([]string{"--store", f.dir, "--read-only", "--json", "messages", "list", "--chat", albumChat}); err != nil {
			t.Fatal(err)
		}
	})
	if err := json.Unmarshal([]byte(output), &got); err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, m := range got.Data.Messages {
		rows = append(rows, fmt.Sprint(m["MsgID"], " ", m["FromMe"], " ", m["MediaType"], " ", m["Text"], " ", m["ParentMsgID"], " ", m["AssociationType"]))
	}
	want := []string{
		albumID + " true  [Album: 1 images, 1 videos] <nil> <nil>",
		photo + " true image  " + albumID + " MEDIA_ALBUM",
		video + " true video  " + albumID + " MEDIA_ALBUM",
		alone + " true image  <nil> <nil>",
	}
	slices.Sort(rows)
	slices.Sort(want)
	if !slices.Equal(rows, want) {
		t.Fatalf("messages list:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

// A line WhatsApp took but the store could not keep is said beside its part,
// which has gone.
func TestAlbumLineNotStoredIsAWarning(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	f.wire.fail = func(_ context.Context, msg *waE2E.Message) error {
		if msg.GetAlbumMessage() != nil {
			return f.db.Close()
		}
		return nil
	}
	resp := f.ask(t, f.part(t, "one.png", album(2, 0)))
	if !resp.OK || !strings.Contains(resp.StoreWarning, "the album's own message") {
		t.Fatalf("answer = %+v, want the part sent and a warning about the line", resp)
	}
}

// Without the store there is no telling whether the line has gone before.
func TestAlbumWithAnUnreadableStoreSendsNothing(t *testing.T) {
	f := newAlbumFixture(t, t.TempDir())
	req := f.part(t, "one.png", album(2, 0))
	f.wire.upload = func(context.Context, io.Reader) error { return f.db.Close() }
	if resp := f.ask(t, req); resp.OK || !strings.HasSuffix(resp.Error, "it was not sent") {
		t.Fatalf("answer = %+v", resp)
	}
	if sent := f.wire.sentMessages(); len(sent) != 0 {
		t.Fatalf("sent %+v", sent)
	}
}
