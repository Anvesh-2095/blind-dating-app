package main

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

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

	roomTTL := envDuration("ROOM_TTL", time.Hour)
	sweepEvery := envDuration("ROOM_SWEEP_INTERVAL", 5*time.Minute)

	hub := chat.NewHub(store, roomTTL)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	hub.StartExpiryWorker(ctx, sweepEvery)
	log.Printf("expiring rooms older than %s, sweeping every %s", roomTTL, sweepEvery)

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

func envDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("%s=%q is not a duration, using %s", key, v, fallback)
		return fallback
	}
	return d
}
