package main

import "sync"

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
}

func (r *chatRoom) removeClient(userID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.clients, userID)
}

func (r *chatRoom) push(message []byte) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, client := range r.clients {
		client.Push(message)
	}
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
		room = newChatRoom(conversationID)
		chatRooms[conversationID] = room
	}
	return room
}

// PushToRoom delivers message to every client currently connected to the
// given conversation. If the room doesn't exist yet (no one has joined),
// this is a no-op.
func PushToRoom(conversationID string, message []byte) {
	chatRoomsMu.RLock()
	room, ok := chatRooms[conversationID]
	chatRoomsMu.RUnlock()

	if !ok {
		return
	}
	room.push(message)
}
