package main

import (
	"log"
	"os"
	"strings"

	"github.com/gin-gonic/gin"

	"chat_service/internal/chat"
)

func main() {
	hosts := strings.Split(envOr("CASSANDRA_HOSTS", "localhost:9042"), ",")
	keyspace := envOr("CASSANDRA_KEYSPACE", "chat")

	store, err := chat.NewCassandraStore(hosts, keyspace)
	if err != nil {
		log.Fatalf("cassandra: %v", err)
	}
	defer store.Close()

	if err := store.EnsureSchema(); err != nil {
		log.Fatalf("cassandra schema: %v", err)
	}
	log.Printf("connected to cassandra at %s (keyspace %q)", strings.Join(hosts, ","), keyspace)

	hub := chat.NewHub(store)

	router := gin.Default()
	router.GET("/", hub.HandleViewer)
	router.POST("/rooms", hub.HandleCreateRoom)
	router.GET("/ws/:roomId", hub.HandleJoinRoom)
	router.GET("/conversations/:roomId", hub.HandleGetConversation)

	if err := router.Run(":" + envOr("PORT", "8080")); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
