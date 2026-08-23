package main

import (
	"log"

	"github.com/gorilla/websocket"
)

const clientSendBuffer = 16

// Client represents one connected websocket connection belonging to a
// single user inside a single conversation ("room").
type Client struct {
	userID         string
	conversationID string
	conn           *websocket.Conn
	send           chan []byte
	room           *chatRoom
}

// NewClient creates a client for the given connection, joins it to the
// conversation's room (creating the room if needed), and starts the
// goroutine that owns all writes to the connection.
func NewClient(conversationID, userID string, conn *websocket.Conn) *Client {
	room := getOrCreateRoom(conversationID)

	client := &Client{
		userID:         userID,
		conversationID: conversationID,
		conn:           conn,
		send:           make(chan []byte, clientSendBuffer),
		room:           room,
	}

	room.addClient(client)
	go client.writePump()
	log.Println("NewClient:", userID, "joined conversation", conversationID)

	return client
}

// Close removes the client from its room and stops its write goroutine.
// Safe to call once per client, typically from a deferred call after the
// connection's read loop exits.
func (c *Client) Close() {
	log.Println("Client.Close:", c.userID, "leaving conversation", c.conversationID)
	c.room.removeClient(c.userID)
	close(c.send)
}

// writePump is the only goroutine allowed to write to the underlying
// connection, since gorilla/websocket does not support concurrent writers.
func (c *Client) writePump() {
	defer c.conn.Close()

	for msg := range c.send {
		if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
			log.Println("write error to", c.userID, ":", err)
			return
		}
	}
}

// Push queues message for delivery to this client without blocking the
// caller. If the client's buffer is full (a slow or stuck reader), the
// message is dropped rather than stalling the sender.
func (c *Client) Push(message []byte) {
	select {
	case c.send <- message:
	default:
		log.Println("dropping message for slow client", c.userID)
	}
}
