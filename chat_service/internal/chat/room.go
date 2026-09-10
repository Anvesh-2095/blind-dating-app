package chat

import (
	"encoding/json"
	"errors"
	"sync"
)

// MaxClientsPerRoom caps every room at exactly two participants.
const MaxClientsPerRoom = 2

var ErrRoomFull = errors.New("room is full")

// Room holds up to two connected clients and relays messages between them.
type Room struct {
	ID string

	hub     *Hub
	mu      sync.RWMutex
	clients map[*Client]bool
}

func newRoom(id string, hub *Hub) *Room {
	return &Room{
		ID:      id,
		hub:     hub,
		clients: make(map[*Client]bool),
	}
}

// Count returns the number of clients currently connected to the room.
func (r *Room) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.clients)
}

// Join adds a client to the room, atomically enforcing MaxClientsPerRoom.
func (r *Room) Join(c *Client) error {
	r.mu.Lock()
	if len(r.clients) >= MaxClientsPerRoom {
		r.mu.Unlock()
		return ErrRoomFull
	}
	r.clients[c] = true
	n := len(r.clients)
	r.mu.Unlock()

	r.broadcastSystem("peer_joined", n)
	return nil
}

// Leave removes a client from the room. If the room becomes empty it is
// dropped from the owning hub; otherwise the remaining peer is notified.
func (r *Room) Leave(c *Client) {
	r.mu.Lock()
	if _, ok := r.clients[c]; ok {
		delete(r.clients, c)
		close(c.send)
	}
	empty := len(r.clients) == 0
	r.mu.Unlock()

	if empty {
		r.hub.removeRoom(r.ID)
		return
	}
	r.broadcastSystem("peer_left", 1)
}

// Broadcast relays data to every client in the room except the sender.
func (r *Room) Broadcast(sender *Client, data []byte) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for c := range r.clients {
		if c == sender {
			continue
		}
		select {
		case c.send <- data:
		default:
		}
	}
}

// systemMessage is the room's own notification format (join/leave events),
// distinct from the chat message envelope in message.go.
type systemMessage struct {
	Type    string `json:"type"`
	Event   string `json:"event"`
	Clients int    `json:"clients"`
}

func (r *Room) broadcastSystem(event string, clients int) {
	b, err := json.Marshal(systemMessage{Type: "system", Event: event, Clients: clients})
	if err != nil {
		return
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	for c := range r.clients {
		select {
		case c.send <- b:
		default:
		}
	}
}
