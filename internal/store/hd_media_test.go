package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHDMediaParentLifecycle(t *testing.T) {
	d := openTestDB(t)
	const lid, pn = "10001@lid", "15550000001@s.whatsapp.net"
	p := UpsertMessageParams{ChatJID: lid, SenderJID: lid, MsgID: "child", Timestamp: time.Unix(100, 0), MediaType: "image", ParentMsgID: "standard", AssociationType: "HD_IMAGE_DUAL_UPLOAD"}
	if err := d.UpsertChatMetadata(lid, "dm", "Synthetic"); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertMessage(p); err != nil {
		t.Fatal(err)
	}
	if row, err := d.GetMessage(lid, p.MsgID); err != nil || row.ParentMsgID != "" {
		t.Fatalf("unresolved parent %q: %v", row.ParentMsgID, err)
	}
	if err := d.UpsertMessage(UpsertMessageParams{ChatJID: lid, SenderJID: lid, MsgID: "standard", Timestamp: time.Unix(99, 0), MediaType: "image"}); err != nil {
		t.Fatal(err)
	}
	// Replaying the same upload without the outer wrapper must not erase its link.
	replay := p
	replay.ParentMsgID, replay.AssociationType = "", ""
	if err := d.UpsertMessage(replay); err != nil {
		t.Fatal(err)
	}
	rows, err := d.ListMessages(ListMessagesParams{ChatJID: lid, Limit: 1})
	if err != nil || len(rows) != 1 || rows[0].ParentMsgID != p.ParentMsgID || rows[0].AssociationType != p.AssociationType {
		t.Fatalf("listed %+v, %v", rows, err)
	}
	if err := d.MigrateLIDToPN(lid, pn); err != nil {
		t.Fatal(err)
	}
	m, err := d.GetMessage(pn, p.MsgID)
	if err != nil || m.ParentMsgID != p.ParentMsgID {
		t.Fatalf("migrated parent = %q, %v", m.ParentMsgID, err)
	}
	if err := d.MarkMessageRevoked(pn, p.MsgID); err != nil {
		t.Fatal(err)
	}
	p.ChatJID, p.SenderJID = pn, pn
	if err := d.UpsertMessage(p); err != nil {
		t.Fatal(err)
	}
	m, err = d.GetMessage(pn, p.MsgID)
	if err != nil || m.ParentMsgID != "" || m.AssociationType != "" {
		t.Fatalf("revoked link = %q, %v", m.ParentMsgID, err)
	}
}

func TestHDParentMustBelongToSameGroupAuthor(t *testing.T) {
	d := openTestDB(t)
	const chat = "123@g.us"
	if err := d.UpsertChatMetadata(chat, "group", "Group"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []UpsertMessageParams{
		{ChatJID: chat, MsgID: "standard", MediaType: "image", SenderJID: "111@s.whatsapp.net", Timestamp: time.Unix(98, 0)},
		{ChatJID: chat, MsgID: "child", MediaType: "image", SenderJID: "222@s.whatsapp.net", Timestamp: time.Unix(99, 0), ParentMsgID: "standard", AssociationType: "HD_IMAGE_DUAL_UPLOAD"},
	} {
		if err := d.UpsertMessage(p); err != nil {
			t.Fatal(err)
		}
	}
	m, err := d.GetMessage(chat, "child")
	if err != nil || m.ParentMsgID != "" || m.AssociationType != "" {
		t.Fatalf("wrong-author link %q: %v", m.ParentMsgID, err)
	}
}

func associationOf(t *testing.T, d *DB, chat, id string) string {
	t.Helper()
	m, err := d.GetMessage(chat, id)
	if err != nil {
		t.Fatal(err)
	}
	place := "-"
	if m.AssociationIndex != nil {
		place = fmt.Sprint(*m.AssociationIndex)
	}
	return m.ParentMsgID + " " + m.AssociationType + " " + place
}

func TestAlbumPartsBelongTogetherByTheAlbumsID(t *testing.T) {
	d := openTestDB(t)
	const chat, ann, bob = "123@g.us", "111@s.whatsapp.net", "222@s.whatsapp.net"
	const none = "  -"
	place := func(i int32) *int32 { return &i }
	if err := d.UpsertChatMetadata(chat, "group", "Group"); err != nil {
		t.Fatal(err)
	}
	store := func(p UpsertMessageParams) {
		t.Helper()
		p.ChatJID = chat
		if err := d.UpsertMessage(p); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Unix(100, 0)
	image := UpsertMessageParams{MsgID: "image", SenderJID: ann, Timestamp: at, MediaType: "image", ParentMsgID: "album", AssociationType: "MEDIA_ALBUM", AssociationIndex: place(0)}
	store(image)
	store(UpsertMessageParams{MsgID: "video", SenderJID: ann, Timestamp: at, MediaType: "video", ParentMsgID: "album", AssociationType: "MEDIA_ALBUM"})
	store(UpsertMessageParams{MsgID: "stranger", SenderJID: bob, Timestamp: at, MediaType: "image", ParentMsgID: "album", AssociationType: "MEDIA_ALBUM", AssociationIndex: place(3)})
	want := func(when string, links map[string]string) {
		t.Helper()
		for id, link := range links {
			if got := associationOf(t, d, chat, id); got != link {
				t.Errorf("%s: %s = %q, want %q", when, id, got, link)
			}
		}
	}
	parts := map[string]string{"image": "album MEDIA_ALBUM 0", "video": "album MEDIA_ALBUM -"}
	want("before the album's row", parts)

	store(UpsertMessageParams{MsgID: "album", SenderJID: ann, Timestamp: at.Add(-time.Second), Text: "[Album: 1 images, 1 videos]"})
	want("with the album's row", parts)
	want("another author's album", map[string]string{"stranger": none, "album": none})

	replay := image
	replay.ParentMsgID, replay.AssociationType, replay.AssociationIndex = "", "", nil
	store(replay)
	if err := d.MarkMessageRevoked(chat, "album"); err != nil {
		t.Fatal(err)
	}
	want("replayed without the link, the album's row deleted", parts)

	if err := d.MarkMessageRevoked(chat, "image"); err != nil {
		t.Fatal(err)
	}
	want("a part deleted for everyone", map[string]string{"image": none, "video": parts["video"]})
}

func TestAlbumPlaceSurvivesAPhoneNumberMigration(t *testing.T) {
	d := openTestDB(t)
	const lid, pn = "10001@lid", "15550000001@s.whatsapp.net"
	place := int32(4)
	if err := d.UpsertChatMetadata(lid, "dm", "Synthetic"); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertMessage(UpsertMessageParams{ChatJID: lid, SenderJID: lid, MsgID: "part", Timestamp: time.Unix(100, 0), MediaType: "image", ParentMsgID: "album", AssociationType: "MEDIA_ALBUM", AssociationIndex: &place}); err != nil {
		t.Fatal(err)
	}
	if err := d.MigrateLIDToPN(lid, pn); err != nil {
		t.Fatal(err)
	}
	if got := associationOf(t, d, pn, "part"); got != "album MEDIA_ALBUM 4" {
		t.Errorf("migrated part = %q", got)
	}
}

// A store with HD links from before the index column keeps its rows and links,
// is readable without the migration, and migrates once.
func TestAssociationIndexMigrationKeepsHDLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wacli.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const chat = "15550000001@s.whatsapp.net"
	if err := d.UpsertChatMetadata(chat, "dm", "Synthetic"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []UpsertMessageParams{
		{MsgID: "standard", MediaType: "video"},
		{MsgID: "hd", MediaType: "video", ParentMsgID: "standard", AssociationType: "HD_VIDEO_DUAL_UPLOAD"},
	} {
		p.ChatJID, p.SenderJID, p.Timestamp = chat, chat, time.Unix(100, 0)
		if err := d.UpsertMessage(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.sql.Exec(`ALTER TABLE hd_media_parents DROP COLUMN association_index;
 DELETE FROM schema_migrations WHERE version = 37`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	dump := func(d *DB) string {
		t.Helper()
		var got string
		if err := d.sql.QueryRow(`SELECT (SELECT count(*) FROM messages) || ' messages, ' ||
 (SELECT group_concat(message_rowid || ' ' || parent_id || ' ' || association_type) FROM hd_media_parents) || ', ' ||
 (SELECT group_concat(name || sql) FROM sqlite_master WHERE tbl_name='hd_media_parents' OR name LIKE 'hd_media%') || ', ' ||
 (SELECT count(*) || ' migrations' FROM schema_migrations)`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	const link = "standard HD_VIDEO_DUAL_UPLOAD -"
	if got := associationOf(t, ro, chat, "hd"); got != link {
		t.Errorf("read before the migration = %q", got)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	var first string
	for run := range 2 {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := associationOf(t, d, chat, "hd"); got != link {
			t.Errorf("run %d: link = %q", run, got)
		}
		if run == 0 {
			first = dump(d)
		} else if got := dump(d); got != first {
			t.Errorf("second run changed the store:\n%s\nafter the first:\n%s", got, first)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.HasPrefix(first, "2 messages, 2 standard HD_VIDEO_DUAL_UPLOAD, ") || !strings.Contains(first, "association_index") {
		t.Errorf("migrated store: %s", first)
	}
}
