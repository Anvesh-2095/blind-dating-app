package chat

import (
	"container/heap"
	"context"
	"log"
	"time"
)

// roomEntry is a room queued for expiry, ordered by when it was created.
type roomEntry struct {
	id        string
	createdAt time.Time
}

// roomQueue is a min-heap of rooms by creation time, so the oldest room is
// always at the front and a sweep can stop at the first one still young
// enough to keep.
type roomQueue []roomEntry

func (q roomQueue) Len() int           { return len(q) }
func (q roomQueue) Less(i, j int) bool { return q[i].createdAt.Before(q[j].createdAt) }
func (q roomQueue) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *roomQueue) Push(x any)        { *q = append(*q, x.(roomEntry)) }
func (q *roomQueue) Pop() any {
	old := *q
	n := len(old)
	last := old[n-1]
	*q = old[:n-1]
	return last
}

// trackForExpiry queues a room to be swept once it ages past the hub's TTL.
func (h *Hub) trackForExpiry(id string, createdAt time.Time) {
	h.expiryMu.Lock()
	defer h.expiryMu.Unlock()
	heap.Push(&h.expiring, roomEntry{id: id, createdAt: createdAt})
}

// StartExpiryWorker sweeps expired rooms every interval until ctx is done.
func (h *Hub) StartExpiryWorker(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.sweepExpired(ctx)
			}
		}
	}()
}

// sweepExpired closes and deletes every room older than the hub's TTL,
// whether or not anyone is still talking in it.
func (h *Hub) sweepExpired(ctx context.Context) {
	cutoff := time.Now().Add(-h.roomTTL)

	for {
		h.expiryMu.Lock()
		if len(h.expiring) == 0 || h.expiring[0].createdAt.After(cutoff) {
			h.expiryMu.Unlock()
			return // the oldest room is still young; nothing behind it can be older
		}
		entry := heap.Pop(&h.expiring).(roomEntry)
		h.expiryMu.Unlock()

		h.expireRoom(ctx, entry.id)
	}
}

// expireRoom ends a room's life: connected clients are disconnected and the
// room record is deleted so it can no longer be joined or revived.
func (h *Hub) expireRoom(ctx context.Context, id string) {
	h.mu.Lock()
	room, live := h.rooms[id]
	if live {
		delete(h.rooms, id)
	}
	h.mu.Unlock()

	if live {
		room.closeAll("room expired")
	}

	if err := h.store.DeleteRoom(ctx, id); err != nil {
		log.Printf("chat: expire room %s: %v", id, err)
		return
	}
	log.Printf("chat: expired room %s", id)
}
