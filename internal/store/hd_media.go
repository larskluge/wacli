package store

import (
	"database/sql"
	"strconv"
	"strings"
)

func migrateHDParents(d *DB) error {
	exists, err := d.tableExists("messages")
	if err != nil || !exists {
		return err
	}
	// The parent need not be present yet. Only the child owns this link.
	_, err = d.sql.Exec(`CREATE TABLE IF NOT EXISTS hd_media_parents (
 message_rowid INTEGER PRIMARY KEY, parent_id TEXT NOT NULL, association_type TEXT NOT NULL);
 CREATE TRIGGER IF NOT EXISTS hd_media_delete AFTER DELETE ON messages BEGIN
 DELETE FROM hd_media_parents WHERE message_rowid=old.rowid; END;
 CREATE TRIGGER IF NOT EXISTS hd_media_clear AFTER UPDATE ON messages
 WHEN new.deleted_at IS NOT NULL OR new.payload_purged_at IS NOT NULL OR new.revoked!=0 OR new.deleted_for_me!=0
 OR old.media_type IS NOT new.media_type
 BEGIN DELETE FROM hd_media_parents WHERE message_rowid=old.rowid; END;`)
	return err
}

// hd_media_parents holds album membership too. A part's place in its album is
// NULL when WhatsApp gives none.
func migrateAssociationIndex(d *DB) error {
	exists, err := d.tableExists("messages")
	if err != nil || !exists {
		return err
	}
	// A store that has had neither migration reaches this one first.
	if err := migrateHDParents(d); err != nil {
		return err
	}
	return d.addMissingColumns("hd_media_parents",
		schemaColumn{"association_index", `ALTER TABLE hd_media_parents ADD COLUMN association_index INTEGER`})
}

func storeAssociation(tx *sql.Tx, p UpsertMessageParams) error {
	_, err := tx.Exec(`INSERT INTO hd_media_parents(message_rowid,parent_id,association_type,association_index)
 SELECT rowid,?,?,? FROM messages WHERE chat_jid=? AND msg_id=? AND media_type=?
 AND deleted_at IS NULL AND payload_purged_at IS NULL AND revoked=0 AND deleted_for_me=0
 AND max(ts,content_ts,edited_ts)<=?
 ON CONFLICT(message_rowid) DO UPDATE SET parent_id=excluded.parent_id,association_type=excluded.association_type,
  association_index=excluded.association_index`,
		p.ParentMsgID, p.AssociationType, p.AssociationIndex, p.ChatJID, p.MsgID, p.MediaType, p.Timestamp.Unix())
	return err
}

func attachMessageMetadata(db queryRows, messages []Message) error {
	if err := attachMessageDiagnostics(db, messages); err != nil {
		return err
	}
	if err := attachMessageLocations(db, messages); err != nil {
		return err
	}
	if err := attachMessageMentions(db, messages); err != nil {
		return err
	}
	return attachMessageAssociations(db, messages)
}

func attachMessageAssociations(db queryRows, messages []Message) error {
	var ids []string
	byID := make(map[int64]*Message)
	for i := range messages {
		m := &messages[i]
		switch m.MediaType {
		case "image", "video", "gif":
			byID[m.rowID] = m
			ids = append(ids, strconv.FormatInt(m.rowID, 10))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// A store opened read-only may be older than the table or its index column.
	var columns int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('hd_media_parents') WHERE name IN ('parent_id','association_index')`).Scan(&columns); err != nil || columns == 0 {
		return err
	}
	index := "hd.association_index"
	if columns == 1 {
		index = "NULL"
	}
	// Resolve on read so out-of-order uploads can link once the parent
	// arrives. A stored parent must have the same author. An album's parts
	// belong together by its ID, with or without the album's own row; an HD
	// upload needs its standard copy.
	rows, err := db.Query(`SELECT hd.message_rowid,hd.parent_id,hd.association_type,` + index + ` FROM hd_media_parents hd
 JOIN messages child ON child.rowid=hd.message_rowid
 LEFT JOIN messages parent ON parent.chat_jid=child.chat_jid AND parent.msg_id=hd.parent_id
 WHERE CASE WHEN parent.rowid IS NULL THEN hd.association_type='MEDIA_ALBUM'
 ELSE parent.from_me=child.from_me
  AND (child.from_me=1 OR (child.sender_jid=parent.sender_jid AND child.sender_jid!=''
       AND child.sender_jid NOT LIKE '%@g.us'))
  AND (hd.association_type='MEDIA_ALBUM' OR (parent.media_type=child.media_type
       AND parent.deleted_at IS NULL AND parent.payload_purged_at IS NULL AND parent.revoked=0 AND parent.deleted_for_me=0)) END
 AND hd.message_rowid IN (` + strings.Join(ids, ",") + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var parent, kind string
		var place *int32
		if err := rows.Scan(&id, &parent, &kind, &place); err != nil {
			return err
		}
		m := byID[id]
		m.ParentMsgID, m.AssociationType, m.AssociationIndex = parent, kind, place
	}
	return rows.Err()
}
