package main

import (
	"context"
	"log"
	"sync"
)

// chatRoom groups the clients currently connected to a single
// conversation so a message can be pushed to everyone in it.
type chatRoom struct {
	conversationID string
	clients        map[string]*Client
	mu             sync.RWMutex
}

func newChatRoom(conversationID string) *chatRoom {
	return &chatRoom{
		conversationID: conversationID,
		clients:        make(map[string]*Client),
	}
}

func (r *chatRoom) addClient(c *Client) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[c.userID] = c
	log.Println("chatRoom:", r.conversationID, "- client", c.userID, "added, room now has", len(r.clients), "connected client(s)")
}

func (r *chatRoom) removeClient(userID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.clients, userID)
	log.Println("chatRoom:", r.conversationID, "- client", userID, "removed, room now has", len(r.clients), "connected client(s)")
}

func (r *chatRoom) push(message []byte) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, client := range r.clients {
		client.Push(message)
	}
}

func (r *chatRoom) getClient(userID string) *Client {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.clients[userID]
}

var (
	chatRooms   = make(map[string]*chatRoom)
	chatRoomsMu sync.RWMutex
)

// getOrCreateRoom returns the room for conversationID, creating and
// registering a new one if this is the first client to join it.
func getOrCreateRoom(conversationID string) *chatRoom {
	chatRoomsMu.Lock()
	defer chatRoomsMu.Unlock()

	room, ok := chatRooms[conversationID]
	if !ok {
		log.Println("getOrCreateRoom: creating new room for conversation", conversationID)
		room = newChatRoom(conversationID)
		chatRooms[conversationID] = room
	}
	return room
}

// DeliverMessage sends message to both participants of conversationID:
// directly if a participant is currently connected, or via their Redis
// offline queue otherwise so it's delivered the next time they connect.
// messageID is the DB row message was persisted as; senderUserID is
// excluded from the is_read update since it's the sender's own message.
func DeliverMessage(ctx context.Context, conversationID, senderUserID string, messageID int64, message []byte) error {
	log.Println("DeliverMessage: looking up participants for conversation", conversationID)
	userID1, userID2, err := GetConversationParticipants(ctx, conversationID)
	if err != nil {
		log.Println("DeliverMessage: could not look up participants for", conversationID, ":", err)
		return err
	}

	chatRoomsMu.RLock()
	room, ok := chatRooms[conversationID]
	chatRoomsMu.RUnlock()

	for _, userID := range []string{userID1, userID2} {
		var client *Client
		if ok {
			client = room.getClient(userID)
		}

		if client != nil {
			log.Println("DeliverMessage:", userID, "is online, pushing message directly")
			client.Push(message)
			if userID != senderUserID {
				if err := MarkMessageRead(ctx, messageID); err != nil {
					log.Println("DeliverMessage: failed to mark message", messageID, "as read for", userID, ":", err)
				}
			}
			continue
		}

		log.Println("DeliverMessage:", userID, "is offline, queuing message")
		if err := QueueOfflineMessage(ctx, userID, conversationID, messageID, message); err != nil {
			log.Println("DeliverMessage: failed to queue offline message for", userID, ":", err)
		}
	}

	return nil
}
