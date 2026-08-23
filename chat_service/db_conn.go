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

// SaveMessage persists one chat message against its conversation.
func SaveMessage(ctx context.Context, conversationID, userID, message string, isRead bool, createdAt time.Time) error {
	_, err := DB.Exec(ctx, `
		INSERT INTO messages (conversation_id, user_id, message, is_read, created_at)
		VALUES ($1, $2, $3, $4, $5)
	`, conversationID, userID, message, isRead, createdAt)
	if err != nil {
		log.Println("SaveMessage: insert failed for conversation", conversationID, ":", err)
		return err
	}
	log.Println("SaveMessage: message from", userID, "saved to conversation", conversationID)
	return nil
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
