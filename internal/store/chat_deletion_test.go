package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

const deletedChatFixture = "15550000001@s.whatsapp.net"

var deletedChatBase = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

// seedDeletedChat stores a chat with messages one minute apart, oldest first,
// and returns their ids.
func seedDeletedChat(t *testing.T, db *DB, jid string, n int) []string {
	t.Helper()
	if err := db.UpsertChat(jid, "dm", "Fixture", deletedChatBase); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "m" + string(rune('0'+i))
		if err := db.UpsertMessage(UpsertMessageParams{
			ChatJID: jid, MsgID: ids[i], Timestamp: deletedChatBase.Add(time.Duration(i) * time.Minute),
			Text: "hello", DisplayText: "hello",
		}); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

func chatDeletedAt(t *testing.T, db *DB, jid string) sql.NullInt64 {
	t.Helper()
	var at sql.NullInt64
	if err := db.sql.QueryRow(`SELECT deleted_at FROM chats WHERE jid = ?`, jid).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func messageDeletion(t *testing.T, db *DB, jid, id string) (deletedAt *time.Time, reason string) {
	t.Helper()
	m, err := db.GetMessage(jid, id)
	if err != nil {
		t.Fatal(err)
	}
	return m.DeletedAt, m.DeletionReason
}

func TestApplyChatDeletionDeletesMessagesThroughRange(t *testing.T) {
	db := openTestDB(t)
	ids := seedDeletedChat(t, db, deletedChatFixture, 3)
	other := seedDeletedChat(t, db, "15550000002@s.whatsapp.net", 1)
	revokedAt := deletedChatBase.Add(30 * time.Second)
	if err := db.UpsertMessage(UpsertMessageParams{
		ChatJID: deletedChatFixture, MsgID: ids[0], Timestamp: deletedChatBase, Revoked: true, DeletedAt: revokedAt,
	}); err != nil {
		t.Fatal(err)
	}
	through := deletedChatBase.Add(time.Minute)
	at := deletedChatBase.Add(10 * time.Minute)

	if err := db.ApplyChatDeletion(ChatDeletion{JIDs: []string{deletedChatFixture}, Through: through, At: at, Chat: true}); err != nil {
		t.Fatal(err)
	}
	if got, reason := messageDeletion(t, db, deletedChatFixture, ids[0]); got == nil || !got.Equal(revokedAt) || reason != MessageDeletionReasonWhatsAppRevoke {
		t.Fatalf("revoked message = %v %q, want its own deletion kept", got, reason)
	}
	if got, reason := messageDeletion(t, db, deletedChatFixture, ids[1]); got == nil || !got.Equal(at) || reason != MessageDeletionReasonChatDeleted {
		t.Fatalf("message at the range end = %v %q, want deleted at %v as %q", got, reason, at, MessageDeletionReasonChatDeleted)
	}
	if got, _ := messageDeletion(t, db, deletedChatFixture, ids[2]); got != nil {
		t.Fatalf("message after the range end deleted at %v, want live", got)
	}
	if got, _ := messageDeletion(t, db, "15550000002@s.whatsapp.net", other[0]); got != nil {
		t.Fatalf("another chat's message deleted at %v", got)
	}
	if got := chatDeletedAt(t, db, deletedChatFixture); got.Valid {
		t.Fatalf("a chat with a message after the range end has chats.deleted_at = %d, want NULL", got.Int64)
	}
}

func TestApplyChatDeletionOfAClearedChatDeletesMessagesOnly(t *testing.T) {
	db := openTestDB(t)
	ids := seedDeletedChat(t, db, deletedChatFixture, 2)
	at := deletedChatBase.Add(10 * time.Minute)

	if err := db.ApplyChatDeletion(ChatDeletion{JIDs: []string{deletedChatFixture}, Through: at, At: at}); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if got, reason := messageDeletion(t, db, deletedChatFixture, id); got == nil || !got.Equal(at) || reason != MessageDeletionReasonChatCleared {
			t.Fatalf("%s = %v %q, want deleted at %v as %q", id, got, reason, at, MessageDeletionReasonChatCleared)
		}
	}
	if got := chatDeletedAt(t, db, deletedChatFixture); got.Valid {
		t.Fatalf("a cleared chat has chats.deleted_at = %d, want NULL", got.Int64)
	}
}

func TestApplyChatDeletionCoversEveryJIDOfTheChat(t *testing.T) {
	db := openTestDB(t)
	lid := "99990000001@lid"
	seedDeletedChat(t, db, deletedChatFixture, 1)
	seedDeletedChat(t, db, lid, 1)
	at := deletedChatBase.Add(10 * time.Minute)

	if err := db.ApplyChatDeletion(ChatDeletion{JIDs: []string{deletedChatFixture, lid}, Through: at, At: at, Chat: true}); err != nil {
		t.Fatal(err)
	}
	for _, jid := range []string{deletedChatFixture, lid} {
		if got, _ := messageDeletion(t, db, jid, "m0"); got == nil {
			t.Fatalf("%s message kept live", jid)
		}
		if got := chatDeletedAt(t, db, jid); !got.Valid {
			t.Fatalf("%s not recorded deleted", jid)
		}
	}
}

// The phone deletes what the action's message range covers. A message sent
// between the range end and the delete itself stays there, so the chat does too,
// whichever of the two the store learns of first. A full app-state sync hands
// over every delete still in the collection, old ones included: one the chat has
// outlived must not take it away again.
func TestChatDeletionLeavesAChatWithAMessageAfterItsRange(t *testing.T) {
	at := deletedChatBase.Add(time.Minute)
	del := ChatDeletion{JIDs: []string{deletedChatFixture}, Through: deletedChatBase, At: at, Chat: true}
	for _, tt := range []struct {
		name string
		// later is when the message after the range was sent; zero for none.
		later time.Time
		// deletions is how often the delete arrives before and after it.
		before, after int
		wantDeleted   bool
	}{
		{name: "message stored first", later: deletedChatBase.Add(35 * time.Second), after: 1},
		{name: "message stored after the delete", later: deletedChatBase.Add(35 * time.Second), before: 1},
		{name: "replayed with a message since", later: at.Add(time.Hour), before: 1, after: 1},
		{name: "replayed with none since", before: 1, after: 1, wantDeleted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := openTestDB(t)
			first := seedDeletedChat(t, db, deletedChatFixture, 1)[0]
			apply := func(times int) {
				t.Helper()
				for range times {
					if err := db.ApplyChatDeletion(del); err != nil {
						t.Fatal(err)
					}
				}
			}
			apply(tt.before)
			if !tt.later.IsZero() {
				if err := db.UpsertMessage(UpsertMessageParams{ChatJID: deletedChatFixture, MsgID: "later", Timestamp: tt.later, Text: "still here", DisplayText: "still here"}); err != nil {
					t.Fatal(err)
				}
			}
			apply(tt.after)

			if got, reason := messageDeletion(t, db, deletedChatFixture, first); got == nil || !got.Equal(at) || reason != MessageDeletionReasonChatDeleted {
				t.Fatalf("message in the range = %v %q, want deleted at %v", got, reason, at)
			}
			if !tt.later.IsZero() {
				if got, _ := messageDeletion(t, db, deletedChatFixture, "later"); got != nil {
					t.Fatalf("message after the range deleted at %v, want live", got)
				}
			}
			if got := chatDeletedAt(t, db, deletedChatFixture); got.Valid != tt.wantDeleted {
				t.Fatalf("chats.deleted_at = %v, want recorded = %v", got, tt.wantDeleted)
			}
		})
	}
}

// A message that could not be read at first is stored as a "(message)" row and
// filled in once its content arrives.
func TestMessageFilledInLaterClearsChatDeleted(t *testing.T) {
	db := openTestDB(t)
	seedDeletedChat(t, db, deletedChatFixture, 1)
	at := deletedChatBase.Add(time.Minute)
	if err := db.ApplyChatDeletion(ChatDeletion{JIDs: []string{deletedChatFixture}, Through: deletedChatBase, At: at, Chat: true}); err != nil {
		t.Fatal(err)
	}
	later := UpsertMessageParams{ChatJID: deletedChatFixture, MsgID: "later", Timestamp: at.Add(time.Minute), DisplayText: "(message)"}
	if err := db.UpsertMessage(later); err != nil {
		t.Fatal(err)
	}
	if got := chatDeletedAt(t, db, deletedChatFixture); !got.Valid {
		t.Fatal("a row without content cleared chats.deleted_at")
	}
	later.Text, later.DisplayText = "hi again", "hi again"
	if err := db.UpsertMessage(later); err != nil {
		t.Fatal(err)
	}
	if got := chatDeletedAt(t, db, deletedChatFixture); got.Valid {
		t.Fatalf("a message filled in later left chats.deleted_at = %d", got.Int64)
	}
}

func TestNewerMessageClearsChatDeleted(t *testing.T) {
	db := openTestDB(t)
	seedDeletedChat(t, db, deletedChatFixture, 1)
	at := deletedChatBase.Add(10 * time.Minute)
	if err := db.ApplyChatDeletion(ChatDeletion{JIDs: []string{deletedChatFixture}, Through: at, At: at, Chat: true}); err != nil {
		t.Fatal(err)
	}

	// Neither an older message history sync brings, nor a reaction, nor a
	// system placeholder, nor a deletion's own row brings the chat back.
	for _, m := range []UpsertMessageParams{
		{ChatJID: deletedChatFixture, MsgID: "history", Timestamp: at, Text: "older", DisplayText: "older"},
		{ChatJID: deletedChatFixture, MsgID: "reaction", Timestamp: at.Add(time.Minute), ReactionToID: "m0", ReactionEmoji: "👍"},
		{ChatJID: deletedChatFixture, MsgID: "system", Timestamp: at.Add(time.Minute), DisplayText: "(message)"},
		{ChatJID: deletedChatFixture, MsgID: "gone", Timestamp: at.Add(time.Minute), DeletedForMe: true, DeletedAt: at.Add(time.Minute)},
	} {
		if err := db.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
		if got := chatDeletedAt(t, db, deletedChatFixture); !got.Valid {
			t.Fatalf("%s cleared chats.deleted_at", m.MsgID)
		}
	}

	if err := db.UpsertMessage(UpsertMessageParams{ChatJID: deletedChatFixture, MsgID: "new", Timestamp: at.Add(time.Second), Text: "hi again", DisplayText: "hi again"}); err != nil {
		t.Fatal(err)
	}
	if got := chatDeletedAt(t, db, deletedChatFixture); got.Valid {
		t.Fatalf("a newer message left chats.deleted_at = %d", got.Int64)
	}
}

func TestChatDeletedMigrationOnAnExistingStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wacli.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedDeletedChat(t, db, deletedChatFixture, 1)
	if _, err := db.sql.Exec(`DROP TRIGGER chats_deleted_cleared;
 DROP TRIGGER chats_deleted_cleared_by_update;
 ALTER TABLE chats DROP COLUMN deleted_at;
 ALTER TABLE chats DROP COLUMN deleted_through;
 DELETE FROM schema_migrations WHERE version IN (35, 36)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := chatDeletedAt(t, db, deletedChatFixture); got.Valid {
		t.Fatalf("migrated chat has deleted_at = %d, want NULL", got.Int64)
	}
	at := deletedChatBase.Add(10 * time.Minute)
	if err := db.ApplyChatDeletion(ChatDeletion{JIDs: []string{deletedChatFixture}, Through: at, At: at, Chat: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertMessage(UpsertMessageParams{ChatJID: deletedChatFixture, MsgID: "new", Timestamp: at.Add(time.Second), Text: "hi", DisplayText: "hi"}); err != nil {
		t.Fatal(err)
	}
	if got := chatDeletedAt(t, db, deletedChatFixture); got.Valid {
		t.Fatal("the migrated store's trigger did not clear chats.deleted_at")
	}
}

// Until migration 36 the store kept only when a chat was deleted, and compared a
// later message with that instead of the delete's range end.
func TestChatDeletedThroughMigrationRepairsAnExistingStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wacli.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(`DROP TRIGGER chats_deleted_cleared;
 DROP TRIGGER chats_deleted_cleared_by_update;
 ALTER TABLE chats DROP COLUMN deleted_through;
 DELETE FROM schema_migrations WHERE version = 36;
 CREATE TRIGGER chats_deleted_cleared AFTER INSERT ON messages
 WHEN new.deleted_at IS NULL
 BEGIN
  UPDATE chats SET deleted_at = NULL WHERE jid = new.chat_jid AND deleted_at IS NOT NULL AND new.ts > deleted_at;
 END`); err != nil {
		t.Fatal(err)
	}
	const (
		gone, kept, reacted, empty = "15550000001@s.whatsapp.net", "15550000002@s.whatsapp.net", "15550000003@s.whatsapp.net", "15550000004@s.whatsapp.net"
	)
	at := deletedChatBase.Add(time.Minute)
	for _, jid := range []string{gone, kept, reacted} {
		seedDeletedChat(t, db, jid, 1)
	}
	if err := db.UpsertChat(empty, "dm", "Fixture", deletedChatBase); err != nil {
		t.Fatal(err)
	}
	between := deletedChatBase.Add(35 * time.Second)
	for _, m := range []UpsertMessageParams{
		{ChatJID: kept, MsgID: "later", Timestamp: between, Text: "still here", DisplayText: "still here"},
		{ChatJID: reacted, MsgID: "reaction", Timestamp: between, ReactionToID: "m0", ReactionEmoji: "👍"},
	} {
		if err := db.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	// What ApplyChatDeletion recorded then, with the range end at m0.
	for _, stmt := range []string{
		`UPDATE messages SET deleted_at = ?, deletion_reason = 'chat_deleted' WHERE msg_id = 'm0'`,
		`UPDATE chats SET deleted_at = ?`,
	} {
		if _, err := db.sql.Exec(stmt, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for jid, want := range map[string]bool{gone: true, kept: false, reacted: true, empty: true} {
		if got := chatDeletedAt(t, db, jid); got.Valid != want {
			t.Errorf("%s: chats.deleted_at = %v, want recorded = %v", jid, got, want)
		}
	}
	// The repaired store knows the range end of a delete it recorded before.
	if err := db.UpsertMessage(UpsertMessageParams{ChatJID: gone, MsgID: "later", Timestamp: between, Text: "still here", DisplayText: "still here"}); err != nil {
		t.Fatal(err)
	}
	if got := chatDeletedAt(t, db, gone); got.Valid {
		t.Errorf("a message after the range end left chats.deleted_at = %d", got.Int64)
	}
}
