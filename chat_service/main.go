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
	IsRead         bool   `json:"is_read"`
	Timestamp      int64  `json:"timestamp"`
}

type broadcastMessage struct {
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
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	conversationID, err := CreateConversation(c.Request.Context(), req.UserID1, req.UserID2)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"conversation_id": conversationID})
}

func sendMessageHandler(c *gin.Context) {
	var req sendMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.Timestamp == 0 {
		req.Timestamp = time.Now().Unix()
	}

	if err := SaveMessage(c.Request.Context(), req.ConversationID, req.UserID, req.Message, req.IsRead, time.Unix(req.Timestamp, 0)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	payload, err := json.Marshal(broadcastMessage{
		ConversationID: req.ConversationID,
		UserID:         req.UserID,
		Message:        req.Message,
		IsRead:         req.IsRead,
		Timestamp:      req.Timestamp,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	PushToRoom(req.ConversationID, payload)

	c.JSON(http.StatusOK, gin.H{"status": "sent"})
}

func main() {
	pool, err := ConnectDB()
	if err != nil {
		log.Fatal("failed to connect to database:", err)
	}
	defer pool.Close()

	router := gin.Default()

	router.GET("/ws", gin.WrapF(handleWS))
	router.POST("/messages", sendMessageHandler)
	router.POST("/conversations", createConversationHandler)

	addr := ":8080"
	log.Println("chat service listening on", addr)
	if err := router.Run(addr); err != nil {
		log.Fatal(err)
	}
}
