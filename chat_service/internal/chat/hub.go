package chat

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	ErrRoomNotFound = errors.New("room not found")
	ErrRoomExpired  = errors.New("room expired")
)

// Hub tracks the rooms with a live relay session. It is a cache of active
// sessions, not the registry of what exists — Cassandra is the source of
// truth, so a dormant room can be rehydrated on demand.
type Hub struct {
	store   *CassandraStore
	roomTTL time.Duration

	mu    sync.RWMutex
	rooms map[string]*Room

	expiryMu sync.Mutex
	expiring roomQueue
}

// NewHub builds a hub whose rooms are swept once they are older than
// roomTTL, regardless of whether anyone is still talking in them.
func NewHub(store *CassandraStore, roomTTL time.Duration) *Hub {
	return &Hub{
		store:   store,
		roomTTL: roomTTL,
		rooms:   make(map[string]*Room),
	}
}

// CreateRoom allocates a new room with a fresh unique ID and records its
// existence so it outlives the process.
func (h *Hub) CreateRoom(ctx context.Context) (*Room, error) {
	id := uuid.NewString()
	if err := h.store.SaveRoom(ctx, id); err != nil {
		return nil, err
	}

	r := newRoom(id, h)
	h.mu.Lock()
	h.rooms[id] = r
	h.mu.Unlock()

	h.trackForExpiry(id, time.Now())
	return r, nil
}

// GetRoom returns a room only if it currently has a live session.
func (h *Hub) GetRoom(id string) (*Room, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	r, ok := h.rooms[id]
	return r, ok
}

// JoinableRoom returns the room for an ID, reviving a dormant one from
// Cassandra if nobody is currently connected to it. Returns ErrRoomNotFound
// if the room was never created.
func (h *Hub) JoinableRoom(ctx context.Context, id string) (*Room, error) {
	if r, ok := h.GetRoom(id); ok {
		return r, nil
	}

	createdAt, exists, err := h.store.RoomCreatedAt(ctx, id)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrRoomNotFound
	}
	// Already past its TTL but not yet swept — treat it as gone rather than
	// reviving a room the next sweep would immediately kill.
	if time.Since(createdAt) >= h.roomTTL {
		return nil, ErrRoomExpired
	}

	// Re-queues a room that may already be queued. expireRoom is idempotent,
	// so a duplicate entry costs one wasted sweep step, nothing more.
	h.trackForExpiry(id, createdAt)

	h.mu.Lock()
	defer h.mu.Unlock()
	// Re-check: another request may have revived it while we hit Cassandra.
	// Without this, concurrent joins would each build a separate Room and
	// silently split the conversation in two.
	if r, ok := h.rooms[id]; ok {
		return r, nil
	}
	r := newRoom(id, h)
	h.rooms[id] = r
	return r, nil
}

// releaseIfEmpty drops a room's live session once everyone has left. The
// room itself survives in Cassandra and can be revived by JoinableRoom.
func (h *Hub) releaseIfEmpty(r *Room) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Someone may have joined between the last Leave and this call.
	if r.Count() > 0 {
		return
	}
	// Only evict this exact room — never a replacement that took its ID.
	if current, ok := h.rooms[r.ID]; ok && current == r {
		delete(h.rooms, r.ID)
	}
}
