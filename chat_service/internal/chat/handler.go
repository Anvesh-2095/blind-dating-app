package chat

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	// TODO: restrict to known origins before this goes anywhere near production.
	CheckOrigin: func(r *http.Request) bool { return true },
}

// HandleCreateRoom creates a fresh room and returns its unique ID.
func (h *Hub) HandleCreateRoom(c *gin.Context) {
	room, err := h.CreateRoom(c.Request.Context())
	if err != nil {
		log.Printf("chat: create room: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create room"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"room_id": room.ID})
}

//go:embed viewer.html
var viewerHTML []byte

// HandleViewer serves the conversation viewer page.
func (h *Hub) HandleViewer(c *gin.Context) {
	c.Data(http.StatusOK, "text/html; charset=utf-8", viewerHTML)
}

// defaultConversationLimit caps an unbounded conversation fetch.
const defaultConversationLimit = 200

// HandleGetConversation returns a room's stored transcript, newest last,
// along with each participant's read position.
func (h *Hub) HandleGetConversation(c *gin.Context) {
	roomID := c.Param("roomId")

	limit := defaultConversationLimit
	if raw := c.Query("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}

	ctx := c.Request.Context()

	stored, err := h.store.GetConversation(ctx, roomID, limit)
	if err != nil {
		log.Printf("chat: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load conversation"})
		return
	}

	receipts, err := h.store.GetReadReceipts(ctx, roomID)
	if err != nil {
		log.Printf("chat: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load read receipts"})
		return
	}

	messages := make([]gin.H, 0, len(stored))
	for _, m := range stored {
		messages = append(messages, gin.H{
			"from":       m.From,
			"body":       m.Body,
			"attachment": m.Attachment,
			"ts":         m.SentAt.UnixMilli(),
			"sent_at":    m.SentAt.UTC(),
		})
	}

	reads := make([]gin.H, 0, len(receipts))
	for _, r := range receipts {
		reads = append(reads, gin.H{
			"user_id":      r.UserID,
			"last_read_ts": r.LastRead.UnixMilli(),
			"last_read_at": r.LastRead.UTC(),
		})
	}

	room, live := h.GetRoom(roomID)
	connected := 0
	if live {
		connected = room.Count()
	}

	c.JSON(http.StatusOK, gin.H{
		"room_id":        roomID,
		"count":          len(messages),
		"messages":       messages,
		"read_receipts":  reads,
		"room_is_active": live,
		"connected_now":  connected,
	})
}

// backlogLimit caps how many missed messages are replayed when a user
// reconnects.
const backlogLimit = 200

// HandleJoinRoom upgrades the request to a WebSocket and joins the caller
// to the room named by the :roomId path param, rejecting a third client.
// The caller identifies itself with a user_id query param; on connect it is
// sent every message it missed since its last read receipt.
func (h *Hub) HandleJoinRoom(c *gin.Context) {
	roomID := c.Param("roomId")

	userID := c.Query("user_id")
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id is required"})
		return
	}

	// Revives a dormant room: a conversation outlives the connections in it.
	room, err := h.JoinableRoom(c.Request.Context(), roomID)
	if errors.Is(err, ErrRoomNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "room not found"})
		return
	}
	if errors.Is(err, ErrRoomExpired) {
		c.JSON(http.StatusGone, gin.H{"error": "room expired"})
		return
	}
	if err != nil {
		log.Printf("chat: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not open room"})
		return
	}
	if room.Count() >= MaxClientsPerRoom {
		c.JSON(http.StatusConflict, gin.H{"error": "room is full"})
		return
	}

	backlog, lastRead, err := h.backlogFor(c.Request.Context(), roomID, userID)
	if err != nil {
		log.Printf("chat: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load conversation"})
		return
	}

	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		log.Printf("chat: websocket upgrade failed: %v", err)
		return
	}

	client := &Client{
		id:   userID,
		room: room,
		conn: conn,
		// Sized to hold the whole backlog, so it can be queued up front
		// without blocking and always precedes live traffic.
		send: make(chan []byte, len(backlog)+sendBuffer),
	}
	client.lastReadAt.Store(lastRead.UnixMilli())

	for _, frame := range backlog {
		client.send <- frame
	}

	if err := room.Join(client); err != nil {
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "room is full"),
			time.Now().Add(writeWait),
		)
		conn.Close()
		return
	}

	go client.writePump()
	go client.readPump()
}

// backlogFor returns the messages a user missed since its last read receipt,
// already marshalled as outbound frames, plus that read timestamp.
func (h *Hub) backlogFor(ctx context.Context, roomID, userID string) ([][]byte, time.Time, error) {
	lastRead, err := h.store.GetLastRead(ctx, roomID, userID)
	if err != nil {
		return nil, time.Time{}, err
	}

	missed, err := h.store.GetMessagesSince(ctx, roomID, lastRead, backlogLimit)
	if err != nil {
		return nil, time.Time{}, err
	}

	frames := make([][]byte, 0, len(missed))
	for _, m := range missed {
		frame, err := json.Marshal(outgoingMessage{
			Type:       "message",
			From:       m.From,
			Body:       m.Body,
			Attachment: m.Attachment,
			Ts:         m.SentAt.UnixMilli(),
		})
		if err != nil {
			continue
		}
		frames = append(frames, frame)
	}
	return frames, lastRead, nil
}
