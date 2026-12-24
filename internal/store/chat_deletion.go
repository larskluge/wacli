package store

import (
	"fmt"
	"strings"
	"time"
)

// ChatDeletion is a chat this account deleted or cleared on another of its
// devices, as WhatsApp's app state reports it (whatsmeow's DeleteChat and
// ClearChat events).
type ChatDeletion struct {
	// JIDs is every JID the store may hold the chat under: its phone-number
	// and LID forms.
	JIDs []string
	// Through is the end of the action's message range: the messages at or
	// before it go, and a later one stays, as it does on the phone.
	Through time.Time
	// At is when the account deleted or cleared the chat.
	At time.Time
	// Chat is whether the chat itself went (DeleteChat), not only its
	// messages (ClearChat).
	Chat bool
}

// ApplyChatDeletion marks the chat's live messages at or before Through
// deleted at At, as chat_deleted or chat_cleared; a message deleted already
// keeps its own deletion. A deleted chat is recorded in chats.deleted_at and
// chats.deleted_through as well, unless the store holds a message later than
// Through: the phone keeps the chat for one it did not have in the range, and a
// full app-state sync hands over old deletes that chats have outlived. A later
// message stored afterwards clears both again (migrateChatDeletedThrough).
func (d *DB) ApplyChatDeletion(del ChatDeletion) error {
	if len(del.JIDs) == 0 {
		return fmt.Errorf("chat JID is required")
	}
	if del.Through.IsZero() || del.At.IsZero() {
		return fmt.Errorf("a chat deletion needs its range end and its time")
	}
	reason := MessageDeletionReasonChatCleared
	if del.Chat {
		reason = MessageDeletionReasonChatDeleted
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(del.JIDs)), ",") + ")"
	jids := make([]any, len(del.JIDs))
	for i, jid := range del.JIDs {
		jids[i] = jid
	}
	at := unix(del.At)

	tx, err := d.sql.BeginTx(storeCtx(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		"UPDATE messages SET deleted_at = ?, deletion_reason = ? WHERE chat_jid IN "+in+" AND ts <= ? AND deleted_at IS NULL",
		append(append([]any{at, reason}, jids...), unix(del.Through))...,
	); err != nil {
		return fmt.Errorf("delete the chat's messages: %w", err)
	}
	if del.Chat {
		through := unix(del.Through)
		args := append(append([]any{at, through}, jids...), at)
		args = append(append(args, jids...), through)
		if _, err := tx.Exec(
			"UPDATE chats SET deleted_at = ?, deleted_through = ? WHERE jid IN "+in+" AND COALESCE(deleted_at, 0) < ?"+
				" AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.chat_jid IN "+in+" AND m.ts > ? AND "+keepsChat("m")+")",
			args...,
		); err != nil {
			return fmt.Errorf("record the chat deleted: %w", err)
		}
	}
	return tx.Commit()
}

// joinedToChats qualifies deleted_at in cond, a condition on the messages table
// named here, for a query that joins chats: both tables have that column.
func joinedToChats(messages, cond string) string {
	return strings.ReplaceAll(cond, "deleted_at", messages+".deleted_at")
}

// keepsChat is the condition on row, a messages row, for one that keeps its chat
// on the phone when it is later than a delete's range. A reaction, a
// content-free "(message)" system row and a deleted row do not.
func keepsChat(row string) string {
	return strings.ReplaceAll(`(ROW.deleted_at IS NULL
 AND COALESCE(ROW.reaction_to_id,'') = '' AND COALESCE(ROW.reaction_emoji,'') = ''
 AND (COALESCE(ROW.display_text,'') != '(message)' OR TRIM(COALESCE(ROW.text,'')) != ''))`, "ROW", row)
}

// migrateChatDeletedAt adds chats.deleted_at, when the account deleted the
// chat (ApplyChatDeletion).
func migrateChatDeletedAt(d *DB) error {
	hasChats, err := d.tableExists("chats")
	if err != nil || !hasChats {
		return err
	}
	return d.addMissingColumns("chats", schemaColumn{"deleted_at", `ALTER TABLE chats ADD COLUMN deleted_at INTEGER`})
}

// migrateChatDeletedThrough adds chats.deleted_through, the end of the message
// range the account deleted the chat through, and the triggers that clear it and
// chats.deleted_at once the chat gets a later message, whether stored so or
// filled in afterwards.
//
// Migration 35 first came with a trigger that compared a message with the time
// of the delete instead, so a store it ran on can hold chats recorded deleted
// although a message sent after the range stays in them. Those are brought back.
// The range end was not kept then: the chat's last message deleted with it
// stands in for it, or the time of the delete where the store holds none.
func migrateChatDeletedThrough(d *DB) error {
	for _, table := range []string{"chats", "messages"} {
		if exists, err := d.tableExists(table); err != nil || !exists {
			return err
		}
	}
	if err := d.addMissingColumns("chats", schemaColumn{"deleted_through", `ALTER TABLE chats ADD COLUMN deleted_through INTEGER`}); err != nil {
		return err
	}
	clear := `
 WHEN ` + keepsChat("new") + `
 BEGIN
  UPDATE chats SET deleted_at = NULL, deleted_through = NULL
  WHERE jid = new.chat_jid AND deleted_at IS NOT NULL AND new.ts > deleted_through;
 END`
	for _, stmt := range []string{
		`UPDATE chats SET deleted_through = COALESCE((SELECT MAX(m.ts) FROM messages m
  WHERE m.chat_jid = chats.jid AND m.deleted_at = chats.deleted_at AND m.deletion_reason = '` + MessageDeletionReasonChatDeleted + `'), deleted_at)
 WHERE deleted_at IS NOT NULL AND deleted_through IS NULL`,
		`UPDATE chats SET deleted_at = NULL, deleted_through = NULL
 WHERE deleted_at IS NOT NULL
  AND EXISTS (SELECT 1 FROM messages m WHERE m.chat_jid = chats.jid AND m.ts > chats.deleted_through AND ` + keepsChat("m") + `)`,
		`DROP TRIGGER IF EXISTS chats_deleted_cleared`,
		`DROP TRIGGER IF EXISTS chats_deleted_cleared_by_update`,
		`CREATE TRIGGER chats_deleted_cleared AFTER INSERT ON messages` + clear,
		`CREATE TRIGGER chats_deleted_cleared_by_update AFTER UPDATE OF text, display_text ON messages` + clear,
	} {
		if _, err := d.sql.Exec(stmt); err != nil {
			return fmt.Errorf("record how far chats were deleted: %w", err)
		}
	}
	return nil
}
