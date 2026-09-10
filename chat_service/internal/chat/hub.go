package chat

import (
	"sync"

	"github.com/google/uuid"
)

// Hub owns every active room, keyed by its unique room ID.
type Hub struct {
	store *CassandraStore

	mu    sync.RWMutex
	rooms map[string]*Room
}

func NewHub(store *CassandraStore) *Hub {
	return &Hub{
		store: store,
		rooms: make(map[string]*Room),
	}
}

// CreateRoom allocates a new room with a fresh unique ID.
func (h *Hub) CreateRoom() *Room {
	id := uuid.NewString()
	r := newRoom(id, h)

	h.mu.Lock()
	h.rooms[id] = r
	h.mu.Unlock()

	return r
}

// GetRoom looks up a room by ID.
func (h *Hub) GetRoom(id string) (*Room, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	r, ok := h.rooms[id]
	return r, ok
}

func (h *Hub) removeRoom(id string) {
	h.mu.Lock()
	delete(h.rooms, id)
	h.mu.Unlock()
}
