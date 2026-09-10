package chat

import (
	"context"
	"encoding/json"
	"log"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 4096
	sendBuffer     = 16
)

// Client represents a single WebSocket connection belonging to a room.
type Client struct {
	id   string
	room *Room
	conn *websocket.Conn
	send chan []byte

	// lastReadAt is the unix-millis timestamp up to which this client has
	// read its peer's messages, set via an incoming "read" frame.
	lastReadAt atomic.Int64
}

// LastReadAt returns the unix-millis timestamp up to which this client has
// read its peer's messages, or 0 if it has not sent a read receipt yet.
func (c *Client) LastReadAt() int64 {
	return c.lastReadAt.Load()
}

// readPump reads chat messages from the socket and hands them to the room
// for relaying to the other client. It owns the client's lifecycle: on exit,
// for any reason, it leaves the room and closes the connection.
func (c *Client) readPump() {
	defer func() {
		c.room.Leave(c)
		c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMessageSize)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("chat: read error in room %s: %v", c.room.ID, err)
			}
			return
		}

		var head frameEnvelope
		if err := json.Unmarshal(raw, &head); err != nil {
			c.sendError("frame must be a JSON object", `try {"body":"hello"}`)
			continue
		}

		if head.Type == "read" {
			c.handleReadReceipt(raw)
			continue
		}

		var in incomingMessage
		if err := json.Unmarshal(raw, &in); err != nil {
			c.sendError("could not decode message", err.Error())
			continue
		}
		hasAttachment := in.Attachment.valid()
		if in.Attachment != nil && !hasAttachment {
			c.sendError("invalid attachment", `needs a url and type "image" or "video"`)
			continue
		}
		if in.Body == "" && !hasAttachment {
			c.sendError("empty message", "provide a body, an attachment, or both")
			continue
		}

		msg := outgoingMessage{
			Type:       "message",
			From:       c.id,
			Body:       in.Body,
			Attachment: in.Attachment,
			Ts:         time.Now().UnixMilli(),
		}

		out, err := json.Marshal(msg)
		if err != nil {
			continue
		}

		// Relay first, then persist: a slow write must not delay delivery.
		c.room.Broadcast(c, out)

		if err := c.room.hub.store.SaveMessage(context.Background(), c.room.ID, msg); err != nil {
			log.Printf("chat: persist message in room %s: %v", c.room.ID, err)
		}
	}
}

// close tells the client why it is being disconnected and shuts the socket.
// Closing the connection makes readPump return, which unwinds the rest of
// the client's lifecycle through its deferred Leave.
//
// WriteControl is safe to call concurrently with writePump's writes.
func (c *Client) close(reason string) {
	_ = c.conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, reason),
		time.Now().Add(writeWait),
	)
	c.conn.Close()
}

// sendError tells this client why its frame was rejected. Dropped if the
// client's queue is already full — it is only advisory.
func (c *Client) sendError(reason, detail string) {
	b, err := json.Marshal(errorMessage{Type: "error", Error: reason, Detail: detail})
	if err != nil {
		return
	}
	select {
	case c.send <- b:
	default:
	}
}

// handleReadReceipt records the client's own read-up-to timestamp and
// relays it to the peer so their UI can reflect it as "seen".
func (c *Client) handleReadReceipt(raw []byte) {
	var in readReceipt
	if err := json.Unmarshal(raw, &in); err != nil || in.ReadTs <= 0 {
		return
	}
	c.lastReadAt.Store(in.ReadTs)

	if err := c.room.hub.store.SaveReadReceipt(
		context.Background(), c.room.ID, c.id, time.UnixMilli(in.ReadTs),
	); err != nil {
		log.Printf("chat: persist read receipt for %s in room %s: %v", c.id, c.room.ID, err)
	}

	out, err := json.Marshal(readReceipt{Type: "read", From: c.id, ReadTs: in.ReadTs})
	if err != nil {
		return
	}
	c.room.Broadcast(c, out)
}

// writePump delivers queued outbound messages and periodic pings to the
// socket. It exits (and closes the connection) once c.send is closed.
func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
