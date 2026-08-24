package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

var DB *pgxpool.Pool

func ConnectDB() (*pgxpool.Pool, error) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:unlockit@localhost:5432/blind_date?sslmode=disable"
	}

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		return nil, err
	}
	log.Println("postgres pool created, pinging...")

	if err := pool.Ping(context.Background()); err != nil {
		pool.Close()
		return nil, err
	}
	log.Println("postgres ping ok, ensuring schema...")

	if err := ensureSchema(context.Background(), pool); err != nil {
		pool.Close()
		return nil, err
	}

	log.Println("connected to postgres")
	DB = pool
	return pool, nil
}

func ensureSchema(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS conversations (
			id TEXT PRIMARY KEY,
			user_id_1 TEXT NOT NULL,
			user_id_2 TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`)
	if err != nil {
		return err
	}

	_, err = pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS messages (
			id BIGSERIAL PRIMARY KEY,
			conversation_id TEXT NOT NULL REFERENCES conversations(id),
			user_id TEXT NOT NULL,
			message TEXT NOT NULL,
			is_read BOOLEAN NOT NULL DEFAULT false,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`)
	return err
}

// SaveMessage persists one chat message against its conversation and
// returns the generated message ID.
func SaveMessage(ctx context.Context, conversationID, userID, message string, isRead bool, createdAt time.Time) (int64, error) {
	var id int64
	err := DB.QueryRow(ctx, `
		INSERT INTO messages (conversation_id, user_id, message, is_read, created_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id
	`, conversationID, userID, message, isRead, createdAt).Scan(&id)
	if err != nil {
		log.Println("SaveMessage: insert failed for conversation", conversationID, ":", err)
		return 0, err
	}
	log.Println("SaveMessage: message from", userID, "saved to conversation", conversationID, "with id", id)
	return id, nil
}

// MarkMessageRead flips a message's is_read flag to true. Called once the
// message has actually been pushed onto a recipient's websocket connection,
// whether delivered live or drained from their offline queue.
func MarkMessageRead(ctx context.Context, messageID int64) error {
	_, err := DB.Exec(ctx, `
		UPDATE messages SET is_read = true WHERE id = $1
	`, messageID)
	if err != nil {
		log.Println("MarkMessageRead: update failed for message", messageID, ":", err)
		return err
	}
	log.Println("MarkMessageRead: message", messageID, "marked as read")
	return nil
}

// Message is one persisted chat message row.
type Message struct {
	ID             int64     `json:"id"`
	ConversationID string    `json:"conversation_id"`
	UserID         string    `json:"user_id"`
	Message        string    `json:"message"`
	IsRead         bool      `json:"is_read"`
	CreatedAt      time.Time `json:"created_at"`
}

// GetMessages returns every message in a conversation, oldest first.
func GetMessages(ctx context.Context, conversationID string) ([]Message, error) {
	rows, err := DB.Query(ctx, `
		SELECT id, conversation_id, user_id, message, is_read, created_at
		FROM messages
		WHERE conversation_id = $1
		ORDER BY created_at ASC, id ASC
	`, conversationID)
	if err != nil {
		log.Println("GetMessages: query failed for conversation", conversationID, ":", err)
		return nil, err
	}
	defer rows.Close()

	messages := make([]Message, 0)
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.UserID, &m.Message, &m.IsRead, &m.CreatedAt); err != nil {
			log.Println("GetMessages: scan failed for conversation", conversationID, ":", err)
			return nil, err
		}
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		log.Println("GetMessages: row iteration failed for conversation", conversationID, ":", err)
		return nil, err
	}

	log.Println("GetMessages:", len(messages), "message(s) found for conversation", conversationID)
	return messages, nil
}

// CreateConversation persists a new connection between exactly two users
// and returns the generated connection ID (conversation_id) that both
// sides then use to join the same chat room over /ws.
func CreateConversation(ctx context.Context, userID1, userID2 string) (string, error) {
	conversationID := uuid.NewString()
	log.Println("CreateConversation: creating conversation", conversationID, "for", userID1, "and", userID2)

	_, err := DB.Exec(ctx, `
		INSERT INTO conversations (id, user_id_1, user_id_2)
		VALUES ($1, $2, $3)
	`, conversationID, userID1, userID2)
	if err != nil {
		log.Println("CreateConversation: insert failed:", err)
		return "", err
	}

	log.Println("CreateConversation: conversation", conversationID, "persisted")
	return conversationID, nil
}

// DeletedConversation identifies a conversation removed by
// DeleteOldConversations, along with its two participants, so callers can
// also prune anything keyed on conversation ID outside of Postgres (e.g.
// each participant's Redis offline queue).
type DeletedConversation struct {
	ID      string
	UserID1 string
	UserID2 string
}

// DeleteOldConversations permanently deletes every conversation (and its
// messages) created before olderThan, and returns the deleted conversations.
func DeleteOldConversations(ctx context.Context, olderThan time.Time) ([]DeletedConversation, error) {
	log.Println("DeleteOldConversations: deleting conversations created before", olderThan)

	tx, err := DB.Begin(ctx)
	if err != nil {
		log.Println("DeleteOldConversations: failed to begin transaction:", err)
		return nil, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT id, user_id_1, user_id_2 FROM conversations WHERE created_at < $1
	`, olderThan)
	if err != nil {
		log.Println("DeleteOldConversations: failed to select old conversations:", err)
		return nil, err
	}
	deleted := make([]DeletedConversation, 0)
	for rows.Next() {
		var dc DeletedConversation
		if err := rows.Scan(&dc.ID, &dc.UserID1, &dc.UserID2); err != nil {
			rows.Close()
			log.Println("DeleteOldConversations: failed to scan old conversation:", err)
			return nil, err
		}
		deleted = append(deleted, dc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		log.Println("DeleteOldConversations: row iteration failed:", err)
		return nil, err
	}
	rows.Close()

	if _, err := tx.Exec(ctx, `
		DELETE FROM messages
		WHERE conversation_id IN (SELECT id FROM conversations WHERE created_at < $1)
	`, olderThan); err != nil {
		log.Println("DeleteOldConversations: failed to delete messages:", err)
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM conversations WHERE created_at < $1
	`, olderThan); err != nil {
		log.Println("DeleteOldConversations: failed to delete conversations:", err)
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		log.Println("DeleteOldConversations: failed to commit transaction:", err)
		return nil, err
	}

	log.Println("DeleteOldConversations: deleted", len(deleted), "conversation(s)")
	return deleted, nil
}

// GetConversationParticipants returns the two user IDs that belong to a
// conversation, regardless of who is currently connected to it.
func GetConversationParticipants(ctx context.Context, conversationID string) (string, string, error) {
	var userID1, userID2 string
	err := DB.QueryRow(ctx, `
		SELECT user_id_1, user_id_2 FROM conversations WHERE id = $1
	`, conversationID).Scan(&userID1, &userID2)
	if err != nil {
		log.Println("GetConversationParticipants: lookup failed for", conversationID, ":", err)
		return "", "", err
	}
	log.Println("GetConversationParticipants:", conversationID, "->", userID1, ",", userID2)
	return userID1, userID2, nil
}
