package chat

import (
	"context"
	"fmt"
	"time"

	"github.com/gocql/gocql"
)

// StoredMessage is a persisted chat message, as read back from Cassandra.
type StoredMessage struct {
	RoomID     string
	MessageID  gocql.UUID // timeuuid: orders the conversation and uniquely IDs the message
	From       string
	Body       string
	Attachment *Attachment
	SentAt     time.Time
}

// StoredAttachment is a persisted attachment, as read back from the
// attachments table. MessageID ties it to its row in messages.
type StoredAttachment struct {
	RoomID     string
	MessageID  gocql.UUID
	From       string
	Attachment Attachment
	SentAt     time.Time
}

// CassandraStore persists chat messages, partitioned by room (conversation) ID.
type CassandraStore struct {
	session *gocql.Session
}

// NewCassandraStore connects to the given Cassandra hosts. The keyspace
// must already exist (its replication strategy is an operational decision
// made outside this service) — call EnsureSchema afterward to create the
// messages table inside it.
func NewCassandraStore(hosts []string, keyspace string) (*CassandraStore, error) {
	cluster := gocql.NewCluster(hosts...)
	cluster.Keyspace = keyspace
	cluster.Consistency = gocql.Quorum

	session, err := cluster.CreateSession()
	if err != nil {
		return nil, fmt.Errorf("chat: connect to cassandra: %w", err)
	}
	return &CassandraStore{session: session}, nil
}

// Close releases the underlying Cassandra session.
func (s *CassandraStore) Close() {
	s.session.Close()
}

// EnsureSchema creates the messages and attachments tables if they don't
// already exist.
//
// Attachments are written to both tables on purpose: Cassandra has no joins,
// so messages keeps an inline copy to serve a conversation in one query,
// while attachments is partitioned for "all media in this room" lookups.
func (s *CassandraStore) EnsureSchema() error {
	if err := s.session.Query(`
		CREATE TABLE IF NOT EXISTS messages (
			room_id         text,
			message_id      timeuuid,
			from_client     text,
			body            text,
			attachment_type text,
			attachment_url  text,
			attachment_mime text,
			PRIMARY KEY (room_id, message_id)
		) WITH CLUSTERING ORDER BY (message_id ASC)
	`).Exec(); err != nil {
		return fmt.Errorf("chat: create messages table: %w", err)
	}

	if err := s.session.Query(`
		CREATE TABLE IF NOT EXISTS attachments (
			room_id     text,
			message_id  timeuuid,
			from_client text,
			type        text,
			url         text,
			mime_type   text,
			PRIMARY KEY (room_id, message_id)
		) WITH CLUSTERING ORDER BY (message_id ASC)
	`).Exec(); err != nil {
		return fmt.Errorf("chat: create attachments table: %w", err)
	}

	if err := s.session.Query(`
		CREATE TABLE IF NOT EXISTS rooms (
			room_id    text PRIMARY KEY,
			created_at timestamp
		)
	`).Exec(); err != nil {
		return fmt.Errorf("chat: create rooms table: %w", err)
	}

	if err := s.session.Query(`
		CREATE TABLE IF NOT EXISTS read_receipts (
			room_id      text,
			user_id      text,
			last_read_ts timestamp,
			PRIMARY KEY (room_id, user_id)
		)
	`).Exec(); err != nil {
		return fmt.Errorf("chat: create read_receipts table: %w", err)
	}
	return nil
}

// SaveMessage persists a single chat message under its room's partition. A
// message carrying an attachment also gets a row in attachments, written in
// the same batch so the two copies cannot diverge.
func (s *CassandraStore) SaveMessage(ctx context.Context, roomID string, msg outgoingMessage) error {
	// The message_id is derived from msg.Ts — the same timestamp the peer sees
	// live — so a client's read_ts can be compared against it exactly.
	sentAt := time.Now()
	if msg.Ts != 0 {
		sentAt = time.UnixMilli(msg.Ts)
	}
	messageID := gocql.UUIDFromTime(sentAt)

	const insertMessage = `
		INSERT INTO messages (room_id, message_id, from_client, body, attachment_type, attachment_url, attachment_mime)
		VALUES (?, ?, ?, ?, ?, ?, ?)`

	if msg.Attachment == nil {
		return s.session.Query(insertMessage,
			roomID, messageID, msg.From, msg.Body, "", "", "",
		).WithContext(ctx).Exec()
	}

	batch := s.session.NewBatch(gocql.LoggedBatch).WithContext(ctx)
	batch.Query(insertMessage,
		roomID, messageID, msg.From, msg.Body,
		string(msg.Attachment.Type), msg.Attachment.URL, msg.Attachment.MimeType)
	batch.Query(`
		INSERT INTO attachments (room_id, message_id, from_client, type, url, mime_type)
		VALUES (?, ?, ?, ?, ?, ?)`,
		roomID, messageID, msg.From,
		string(msg.Attachment.Type), msg.Attachment.URL, msg.Attachment.MimeType)

	return s.session.ExecuteBatch(batch)
}

const selectMessages = `
	SELECT room_id, message_id, from_client, body, attachment_type, attachment_url, attachment_mime
	FROM messages
	WHERE room_id = ?`

// GetConversation returns up to limit messages for a room, oldest first.
func (s *CassandraStore) GetConversation(ctx context.Context, roomID string, limit int) ([]StoredMessage, error) {
	iter := s.session.Query(selectMessages+` LIMIT ?`, roomID, limit).WithContext(ctx).Iter()

	out, err := scanMessages(iter)
	if err != nil {
		return nil, fmt.Errorf("chat: query conversation %s: %w", roomID, err)
	}
	return out, nil
}

// GetMessagesSince returns up to limit messages sent strictly after the given
// time, oldest first. A zero time returns the conversation from the start.
func (s *CassandraStore) GetMessagesSince(ctx context.Context, roomID string, since time.Time, limit int) ([]StoredMessage, error) {
	if since.IsZero() {
		return s.GetConversation(ctx, roomID, limit)
	}

	// MaxTimeUUID is the largest possible timeuuid for that instant, so ">"
	// excludes messages sent at exactly `since` rather than replaying them.
	iter := s.session.Query(selectMessages+` AND message_id > ? LIMIT ?`,
		roomID, gocql.MaxTimeUUID(since), limit).WithContext(ctx).Iter()

	out, err := scanMessages(iter)
	if err != nil {
		return nil, fmt.Errorf("chat: query messages since %s in %s: %w", since, roomID, err)
	}
	return out, nil
}

func scanMessages(iter *gocql.Iter) ([]StoredMessage, error) {
	var out []StoredMessage
	for {
		var m StoredMessage
		var attType, attURL, attMime string
		if !iter.Scan(&m.RoomID, &m.MessageID, &m.From, &m.Body, &attType, &attURL, &attMime) {
			break
		}
		if attType != "" {
			m.Attachment = &Attachment{Type: AttachmentType(attType), URL: attURL, MimeType: attMime}
		}
		m.SentAt = m.MessageID.Time()
		out = append(out, m)
	}
	return out, iter.Close()
}

// SaveReadReceipt records how far a user has read in a room.
func (s *CassandraStore) SaveReadReceipt(ctx context.Context, roomID, userID string, readAt time.Time) error {
	return s.session.Query(`
		INSERT INTO read_receipts (room_id, user_id, last_read_ts)
		VALUES (?, ?, ?)
	`, roomID, userID, readAt).WithContext(ctx).Exec()
}

// SaveRoom records that a room exists, so it can be rejoined after every
// participant has disconnected and the in-memory session is gone.
func (s *CassandraStore) SaveRoom(ctx context.Context, roomID string) error {
	return s.session.Query(`
		INSERT INTO rooms (room_id, created_at) VALUES (?, ?)
	`, roomID, time.Now()).WithContext(ctx).Exec()
}

// RoomCreatedAt returns when a room was created and whether it still exists,
// regardless of whether anyone is connected or anything has been said in it.
func (s *CassandraStore) RoomCreatedAt(ctx context.Context, roomID string) (time.Time, bool, error) {
	var createdAt time.Time
	err := s.session.Query(`
		SELECT created_at FROM rooms WHERE room_id = ?
	`, roomID).WithContext(ctx).Scan(&createdAt)

	if err == gocql.ErrNotFound {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("chat: look up room %s: %w", roomID, err)
	}
	return createdAt, true, nil
}

// DeleteRoom removes a room's record, making it unjoinable. The transcript
// in messages/attachments is deliberately left in place.
func (s *CassandraStore) DeleteRoom(ctx context.Context, roomID string) error {
	return s.session.Query(`
		DELETE FROM rooms WHERE room_id = ?
	`, roomID).WithContext(ctx).Exec()
}

// RoomReadReceipt is one user's read position within a room.
type RoomReadReceipt struct {
	UserID   string
	LastRead time.Time
}

// GetReadReceipts returns every user's read position in a room.
func (s *CassandraStore) GetReadReceipts(ctx context.Context, roomID string) ([]RoomReadReceipt, error) {
	iter := s.session.Query(`
		SELECT user_id, last_read_ts FROM read_receipts WHERE room_id = ?
	`, roomID).WithContext(ctx).Iter()

	var out []RoomReadReceipt
	for {
		var r RoomReadReceipt
		if !iter.Scan(&r.UserID, &r.LastRead) {
			break
		}
		out = append(out, r)
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("chat: query read receipts for %s: %w", roomID, err)
	}
	return out, nil
}

// GetLastRead returns how far a user has read in a room. A user who has never
// sent a receipt gets the zero time, meaning "has read nothing".
func (s *CassandraStore) GetLastRead(ctx context.Context, roomID, userID string) (time.Time, error) {
	var lastRead time.Time
	err := s.session.Query(`
		SELECT last_read_ts FROM read_receipts WHERE room_id = ? AND user_id = ?
	`, roomID, userID).WithContext(ctx).Scan(&lastRead)

	if err == gocql.ErrNotFound {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("chat: query last read for %s in %s: %w", userID, roomID, err)
	}
	return lastRead, nil
}

// GetRoomAttachments returns up to limit attachments sent in a room, oldest
// first, each with the client that sent it.
func (s *CassandraStore) GetRoomAttachments(ctx context.Context, roomID string, limit int) ([]StoredAttachment, error) {
	iter := s.session.Query(`
		SELECT room_id, message_id, from_client, type, url, mime_type
		FROM attachments
		WHERE room_id = ?
		LIMIT ?
	`, roomID, limit).WithContext(ctx).Iter()

	var out []StoredAttachment
	for {
		var a StoredAttachment
		var attType string
		if !iter.Scan(&a.RoomID, &a.MessageID, &a.From, &attType, &a.Attachment.URL, &a.Attachment.MimeType) {
			break
		}
		a.Attachment.Type = AttachmentType(attType)
		a.SentAt = a.MessageID.Time()
		out = append(out, a)
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("chat: query attachments %s: %w", roomID, err)
	}
	return out, nil
}
