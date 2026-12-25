package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/openclaw/wacli/internal/store"
)

// Every JSON reader of the archive gets the same three fields, and none of them
// for a message without a link.
func TestMessageJSONCarriesAlbumAndHDLinks(t *testing.T) {
	storeDir := t.TempDir()
	db, err := store.Open(filepath.Join(storeDir, "wacli.db"))
	if err != nil {
		t.Fatal(err)
	}
	const chat = "15550000001@s.whatsapp.net"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	if err := db.UpsertChat(chat, "dm", "Ann", at); err != nil {
		t.Fatal(err)
	}
	first := int32(0)
	for i, p := range []store.UpsertMessageParams{
		{MsgID: "album", Text: "[Album: 2 images]"},
		{MsgID: "photo", MediaType: "image", ParentMsgID: "album", AssociationType: "MEDIA_ALBUM", AssociationIndex: &first},
		{MsgID: "photo2", MediaType: "image", ParentMsgID: "album", AssociationType: "MEDIA_ALBUM"},
		{MsgID: "photo-hd", MediaType: "image", ParentMsgID: "photo", AssociationType: "HD_IMAGE_DUAL_UPLOAD"},
	} {
		p.ChatJID, p.SenderJID, p.Timestamp = chat, chat, at.Add(time.Duration(i)*time.Second)
		if err := db.UpsertMessage(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"album": "", "photo": "ParentMsgID=album AssociationType=MEDIA_ALBUM AssociationIndex=0 ",
		"photo2":   "ParentMsgID=album AssociationType=MEDIA_ALBUM ",
		"photo-hd": "ParentMsgID=photo AssociationType=HD_IMAGE_DUAL_UPLOAD ",
	}
	check := func(command string, messages ...map[string]any) {
		t.Helper()
		for _, m := range messages {
			got := ""
			for _, field := range []string{"ParentMsgID", "AssociationType", "AssociationIndex"} {
				if v, ok := m[field]; ok {
					got += fmt.Sprintf("%s=%v ", field, v)
				}
			}
			if id := fmt.Sprint(m["MsgID"]); got != want[id] {
				t.Errorf("%s: %s has %q, want %q", command, id, got, want[id])
			}
		}
	}
	read := func(args ...string) []byte {
		t.Helper()
		return []byte(captureRootStdout(t, func() {
			if err := execute(append([]string{"--store", storeDir, "--read-only", "--json", "messages"}, args...)); err != nil {
				t.Fatal(err)
			}
		}))
	}
	for _, command := range []string{"list", "export"} {
		var got struct {
			Data struct {
				Messages []map[string]any `json:"messages"`
			} `json:"data"`
		}
		if err := json.Unmarshal(read(command, "--chat", chat), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Data.Messages) != len(want) {
			t.Fatalf("%s returned %d messages", command, len(got.Data.Messages))
		}
		check(command, got.Data.Messages...)
	}
	for id := range want {
		var got struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(read("show", "--chat", chat, "--id", id), &got); err != nil {
			t.Fatal(err)
		}
		if got.Data["MsgID"] != id {
			t.Fatalf("show %s returned %v", id, got.Data["MsgID"])
		}
		check("show", got.Data)
	}
}
