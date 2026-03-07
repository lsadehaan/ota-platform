package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/db"
	"ota-platform/internal/otamanager"
)

func main() {
	// 1. Initialize logger.
	logger, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Sync()

	// 2. Read config from environment.
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		logger.Fatal("DATABASE_URL environment variable is required")
	}

	kafkaBrokersStr := os.Getenv("KAFKA_BROKERS")
	if kafkaBrokersStr == "" {
		kafkaBrokersStr = "localhost:9092"
	}
	kafkaBrokers := strings.Split(kafkaBrokersStr, ",")

	port := os.Getenv("OTA_MANAGER_PORT")
	if port == "" {
		port = "8080"
	}

	// 3. Connect to database.
	database, err := db.Connect(databaseURL)
	if err != nil {
		logger.Fatal("failed to connect to database", zap.Error(err))
	}
	logger.Info("connected to database")

	// 4. Create WebSocket hub and start it.
	wsHub := otamanager.NewWSHub(logger.Named("ws"))
	go wsHub.Run()
	logger.Info("websocket hub started")

	// 5. Create Kafka producer for send-sms topic.
	smsProducer := otamanager.NewSendSMSProducer(kafkaBrokers, logger.Named("sms-producer"))
	defer smsProducer.Close()
	logger.Info("kafka send-sms producer created")

	// 6. Create CampaignService.
	campaignSvc := otamanager.NewCampaignService(database, smsProducer, wsHub, logger.Named("campaign"))

	// 7. Create and start Kafka consumers (DLR, MO).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	consumerMgr := otamanager.NewConsumerManager(kafkaBrokers, campaignSvc, logger.Named("consumers"))
	consumerMgr.Start(ctx)
	defer consumerMgr.Close()
	logger.Info("kafka consumers started")

	// 8. Create API and setup router.
	api := otamanager.NewAPI(database, campaignSvc, wsHub, logger.Named("api"))
	router := api.SetupRouter()

	// 9. Start HTTP server.
	listenAddr := fmt.Sprintf(":%s", port)
	srv := &http.Server{
		Addr:         listenAddr,
		Handler:      router,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		logger.Info("HTTP server starting", zap.String("addr", listenAddr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("HTTP server error", zap.Error(err))
		}
	}()

	// 10. Wait for shutdown signal and perform graceful shutdown.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	logger.Info("received shutdown signal", zap.String("signal", sig.String()))

	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("HTTP server shutdown error", zap.Error(err))
	}

	logger.Info("ota-manager shut down gracefully")
}
