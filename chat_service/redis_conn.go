package main

import (
	"context"
	"encoding/json"
	"log"
	"os"

	"github.com/redis/go-redis/v9"
)

var RDB *redis.Client

// QueuedMessage is one offline-queued message: the DB id it corresponds to
// (so it can be marked read once delivered) plus the raw payload to push
// to the client unchanged.
type QueuedMessage struct {
	ID      int64  `json:"id"`
	Payload []byte `json:"payload"`
}

func ConnectRedis() (*redis.Client, error) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}
	log.Println("connecting to redis at", addr)

	client := redis.NewClient(&redis.Options{Addr: addr})
	if err := client.Ping(context.Background()).Err(); err != nil {
		return nil, err
	}

	log.Println("connected to redis")
	RDB = client
	return client, nil
}

func offlineQueueKey(userID string) string {
	return "offline_queue:" + userID
}

// QueueOfflineMessage appends a message payload to a user's offline queue,
// to be delivered the next time they connect. messageID is the DB row this
// payload was persisted as, so it can be marked read once actually delivered.
func QueueOfflineMessage(ctx context.Context, userID string, messageID int64, payload []byte) error {
	log.Println("QueueOfflineMessage: queuing message for offline user", userID)

	data, err := json.Marshal(QueuedMessage{ID: messageID, Payload: payload})
	if err != nil {
		log.Println("QueueOfflineMessage: failed to marshal envelope for", userID, ":", err)
		return err
	}

	if err := RDB.RPush(ctx, offlineQueueKey(userID), data).Err(); err != nil {
		log.Println("QueueOfflineMessage: failed to queue for", userID, ":", err)
		return err
	}
	log.Println("QueueOfflineMessage: queued for", userID)
	return nil
}

// DrainOfflineQueue returns, and atomically removes, every message queued
// for userID. Called when a user connects so they receive what they missed.
func DrainOfflineQueue(ctx context.Context, userID string) ([]QueuedMessage, error) {
	key := offlineQueueKey(userID)
	log.Println("DrainOfflineQueue: draining queue for", userID)

	pipe := RDB.TxPipeline()
	rangeCmd := pipe.LRange(ctx, key, 0, -1)
	pipe.Del(ctx, key)
	if _, err := pipe.Exec(ctx); err != nil {
		log.Println("DrainOfflineQueue: failed to drain queue for", userID, ":", err)
		return nil, err
	}

	values := rangeCmd.Val()
	messages := make([]QueuedMessage, 0, len(values))
	for _, v := range values {
		var qm QueuedMessage
		if err := json.Unmarshal([]byte(v), &qm); err != nil {
			log.Println("DrainOfflineQueue: failed to unmarshal queued message for", userID, ":", err)
			continue
		}
		messages = append(messages, qm)
	}
	log.Println("DrainOfflineQueue:", len(messages), "queued message(s) found for", userID)
	return messages, nil
}
