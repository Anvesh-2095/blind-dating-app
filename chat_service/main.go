package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

type sendMessageRequest struct {
	ConversationID string `json:"conversation_id" binding:"required"`
	UserID         string `json:"user_id" binding:"required"`
	Message        string `json:"message" binding:"required"`
	Timestamp      int64  `json:"timestamp"`
}

type broadcastMessage struct {
	ID             int64  `json:"id"`
	ConversationID string `json:"conversation_id"`
	UserID         string `json:"user_id"`
	Message        string `json:"message"`
	IsRead         bool   `json:"is_read"`
	Timestamp      int64  `json:"timestamp"`
}

type createConversationRequest struct {
	UserID1 string `json:"user_id_1" binding:"required"`
	UserID2 string `json:"user_id_2" binding:"required"`
}

func createConversationHandler(c *gin.Context) {
	var req createConversationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Println("createConversation: invalid request body:", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	log.Println("createConversation: request received for users", req.UserID1, "and", req.UserID2)

	conversationID, err := CreateConversation(c.Request.Context(), req.UserID1, req.UserID2)
	if err != nil {
		log.Println("createConversation: failed to create conversation:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	log.Println("createConversation: created conversation", conversationID)

	c.JSON(http.StatusCreated, gin.H{"conversation_id": conversationID})
}

func sendMessageHandler(c *gin.Context) {
	var req sendMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Println("sendMessage: invalid request body:", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	log.Println("sendMessage: request received for conversation", req.ConversationID, "from user", req.UserID)

	if req.Timestamp == 0 {
		req.Timestamp = time.Now().Unix()
	}

	messageID, err := SaveMessage(c.Request.Context(), req.ConversationID, req.UserID, req.Message, false, time.Unix(req.Timestamp, 0))
	if err != nil {
		log.Println("sendMessage: failed to save message:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	log.Println("sendMessage: message saved for conversation", req.ConversationID)

	payload, err := json.Marshal(broadcastMessage{
		ID:             messageID,
		ConversationID: req.ConversationID,
		UserID:         req.UserID,
		Message:        req.Message,
		IsRead:         false,
		Timestamp:      req.Timestamp,
	})
	if err != nil {
		log.Println("sendMessage: failed to marshal payload:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if err := DeliverMessage(c.Request.Context(), req.ConversationID, req.UserID, messageID, payload); err != nil {
		log.Println("sendMessage: failed to deliver message:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	log.Println("sendMessage: message delivered for conversation", req.ConversationID)

	c.JSON(http.StatusOK, gin.H{"status": "sent"})
}

func getMessagesHandler(c *gin.Context) {
	conversationID := c.Param("id")
	log.Println("getMessages: request received for conversation", conversationID)

	messages, err := GetMessages(c.Request.Context(), conversationID)
	if err != nil {
		log.Println("getMessages: failed to fetch messages for", conversationID, ":", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	log.Println("getMessages: returning", len(messages), "message(s) for conversation", conversationID)

	c.JSON(http.StatusOK, gin.H{"messages": messages})
}

func main() {
	log.Println("connecting to database...")
	pool, err := ConnectDB()
	if err != nil {
		log.Fatal("failed to connect to database:", err)
	}
	defer pool.Close()

	log.Println("connecting to redis...")
	rdb, err := ConnectRedis()
	if err != nil {
		log.Fatal("failed to connect to redis:", err)
	}
	defer rdb.Close()

	router := gin.Default()

	router.GET("/ws", gin.WrapF(handleWS))
	router.POST("/messages", sendMessageHandler)
	router.GET("/conversations/:id/messages", getMessagesHandler)
	router.POST("/conversations", createConversationHandler)
	log.Println("routes registered: GET /ws, POST /messages, GET /conversations/:id/messages, POST /conversations")

	addr := ":8080"
	log.Println("chat service listening on", addr)
	if err := router.Run(addr); err != nil {
		log.Fatal(err)
	}
}
