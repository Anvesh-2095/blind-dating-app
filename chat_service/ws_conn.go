package main

import (
	"log"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

func handleWS(w http.ResponseWriter, r *http.Request) {
	conversationID := r.URL.Query().Get("conversation_id")
	userID := r.URL.Query().Get("user_id")
	if conversationID == "" || userID == "" {
		log.Println("handleWS: rejected connection, missing conversation_id or user_id")
		http.Error(w, "conversation_id and user_id query params are required", http.StatusBadRequest)
		return
	}
	log.Println("handleWS: upgrade requested by", userID, "for conversation", conversationID)

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("upgrade error:", err)
		return
	}
	log.Println("handleWS: websocket upgrade succeeded for", userID)

	client := NewClient(conversationID, userID, conn)
	log.Println("client connected:", userID, "conversation:", conversationID)

	log.Println("handleWS: checking offline queue for", userID)
	queued, err := DrainOfflineQueue(r.Context(), userID)
	if err != nil {
		log.Println("failed to drain offline queue for", userID, ":", err)
	}
	for i, qm := range queued {
		log.Println("handleWS: delivering queued message", i+1, "of", len(queued), "to", userID)
		client.Push(qm.Payload)
		if err := MarkMessageRead(r.Context(), qm.ID); err != nil {
			log.Println("handleWS: failed to mark queued message", qm.ID, "as read for", userID, ":", err)
		}
	}

	defer func() {
		client.Close()
		log.Println("client disconnected:", userID, "conversation:", conversationID)
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			log.Println("read error:", err)
			break
		}

		log.Printf("received in conversation %s from %s: %s", conversationID, userID, msg)

		log.Println("handleWS: saving message from", userID)
		messageID, err := SaveMessage(r.Context(), conversationID, userID, string(msg), false, time.Now())
		if err != nil {
			log.Println("failed to save message:", err)
			continue
		}

		log.Println("handleWS: delivering message from", userID)
		if err := DeliverMessage(r.Context(), conversationID, userID, messageID, msg); err != nil {
			log.Println("failed to deliver message:", err)
		}
	}
}
