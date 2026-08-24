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
// (so it can be marked read once delivered), the conversation it belongs to
// (so it can be pruned if that conversation is deleted), plus the raw
// payload to push to the client unchanged.
type QueuedMessage struct {
	ID             int64  `json:"id"`
	ConversationID string `json:"conversation_id"`
	Payload        []byte `json:"payload"`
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
func QueueOfflineMessage(ctx context.Context, userID, conversationID string, messageID int64, payload []byte) error {
	log.Println("QueueOfflineMessage: queuing message for offline user", userID)

	data, err := json.Marshal(QueuedMessage{ID: messageID, ConversationID: conversationID, Payload: payload})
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

// RemoveQueuedConversations strips any queued messages belonging to
// conversationIDs out of userID's offline queue, e.g. after those
// conversations have been deleted. Entries that fail to unmarshal are kept
// as-is rather than risk dropping an unrelated message.
func RemoveQueuedConversations(ctx context.Context, userID string, conversationIDs map[string]struct{}) error {
	if len(conversationIDs) == 0 {
		return nil
	}

	key := offlineQueueKey(userID)
	values, err := RDB.LRange(ctx, key, 0, -1).Result()
	if err != nil {
		log.Println("RemoveQueuedConversations: failed to read queue for", userID, ":", err)
		return err
	}

	kept := make([]interface{}, 0, len(values))
	removed := 0
	for _, v := range values {
		var qm QueuedMessage
		if err := json.Unmarshal([]byte(v), &qm); err != nil {
			kept = append(kept, v)
			continue
		}
		if _, deleted := conversationIDs[qm.ConversationID]; deleted {
			removed++
			continue
		}
		kept = append(kept, v)
	}

	if removed == 0 {
		return nil
	}

	pipe := RDB.TxPipeline()
	pipe.Del(ctx, key)
	if len(kept) > 0 {
		pipe.RPush(ctx, key, kept...)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		log.Println("RemoveQueuedConversations: failed to rewrite queue for", userID, ":", err)
		return err
	}

	log.Println("RemoveQueuedConversations: removed", removed, "queued message(s) for", userID)
	return nil
}
