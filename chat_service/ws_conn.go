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
		http.Error(w, "conversation_id and user_id query params are required", http.StatusBadRequest)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("upgrade error:", err)
		return
	}

	client := NewClient(conversationID, userID, conn)
	log.Println("client connected:", userID, "conversation:", conversationID)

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

		if err := SaveMessage(r.Context(), conversationID, userID, string(msg), false, time.Now()); err != nil {
			log.Println("failed to save message:", err)
		}

		PushToRoom(conversationID, msg)
	}
}
