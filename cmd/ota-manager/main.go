package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/db"
	kafkapkg "ota-platform/internal/kafka"
	"ota-platform/internal/otamanager"
	redispkg "ota-platform/internal/redis"
)

func main() {
	logger, _ := zap.NewProduction()
	defer logger.Sync()

	// --- Config from env ---
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		logger.Fatal("DATABASE_URL required")
	}
	kafkaBrokers := strings.Split(getEnv("KAFKA_BROKERS", "localhost:9092"), ",")
	redisAddr := getEnv("REDIS_ADDR", "localhost:6379")
	redisPassword := os.Getenv("REDIS_PASSWORD")
	port := getEnv("OTA_MANAGER_PORT", "8080")

	// --- Database ---
	database, err := db.Connect(databaseURL)
	if err != nil {
		logger.Fatal("database connection failed", zap.Error(err))
	}
	logger.Info("database connected")

	// --- Redis ---
	rdb, err := redispkg.NewClient(redispkg.Config{
		Addr:     redisAddr,
		Password: redisPassword,
	}, logger.Named("redis"))
	if err != nil {
		logger.Fatal("redis connection failed", zap.Error(err))
	}
	defer rdb.Close()
	logger.Info("redis connected")

	// --- Kafka Producers ---
	smsProducer := kafkapkg.NewProducer(kafkaBrokers, "send-sms", logger.Named("sms-producer"))
	defer smsProducer.Close()

	logProducer := kafkapkg.NewProducer(kafkaBrokers, "message-log", logger.Named("log-producer"))
	defer logProducer.Close()

	eventProducer := kafkapkg.NewProducer(kafkaBrokers, "card-events", logger.Named("event-producer"))
	defer eventProducer.Close()

	// --- WebSocket Hub ---
	wsHub := otamanager.NewWSHub(logger.Named("ws"))
	go wsHub.Run()

	// --- Card Worker ---
	cardWorker := otamanager.NewCardWorker(database, rdb, smsProducer, logProducer, eventProducer, wsHub, logger.Named("card-worker"))

	// --- Campaign Service (for API) ---
	campaignSvc := otamanager.NewCampaignService(database, rdb, wsHub, logger.Named("campaign"))

	// --- Outbox Publisher ---
	outboxPub := otamanager.NewOutboxPublisher(database, eventProducer, logger.Named("outbox"))

	// --- Log Writer ---
	logWriter := otamanager.NewLogWriter(database, kafkaBrokers, logger.Named("log-writer"))

	// --- Consumer Manager (card-events) ---
	consumerMgr := otamanager.NewConsumerManager(kafkaBrokers, cardWorker, logger.Named("consumer"))

	// --- REST API ---
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	api := otamanager.NewAPI(database, campaignSvc, wsHub, logger.Named("api"))
	router := api.SetupRouter()

	// --- Start background services ---
	go outboxPub.Start(ctx)
	go logWriter.Start(ctx)
	go consumerMgr.Start(ctx)

	// --- HTTP Server ---
	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      router,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		logger.Info("HTTP server starting", zap.String("port", port))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("HTTP server error", zap.Error(err))
		}
	}()

	// --- Graceful shutdown ---
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	logger.Info("shutting down...")

	cancel() // stop background services

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("HTTP server shutdown error", zap.Error(err))
	}

	consumerMgr.Close()
	logWriter.Close()

	logger.Info("shutdown complete")
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
