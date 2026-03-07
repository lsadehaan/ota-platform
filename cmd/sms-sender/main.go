package main

import (
	"context"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"go.uber.org/zap"

	redispkg "ota-platform/internal/redis"
	"ota-platform/internal/smpp"
	"ota-platform/internal/smssender"
)

func main() {
	logger, _ := zap.NewProduction()
	defer logger.Sync()

	// --- SMPP Config ---
	smppConfig := smpp.Config{
		Host:           getEnv("SMPP_HOST", "localhost"),
		Port:           getEnvInt("SMPP_PORT", 2775),
		SystemID:       getEnv("SMPP_SYSTEM_ID", "smppclient"),
		Password:       getEnv("SMPP_PASSWORD", "password"),
		SourceAddr:     os.Getenv("SMPP_SOURCE_ADDR"),
		SourceAddrTON:  0x05,
		SourceAddrNPI:  0x00,
		EnquireLinkSec: 30,
	}

	// --- Pool Config ---
	poolConfig := smpp.PoolConfig{
		Connections: getEnvInt("SMPP_CONNECTIONS", 5),
		WindowSize:  getEnvInt("SMPP_WINDOW_SIZE", 10),
	}

	// --- Kafka ---
	kafkaBrokers := strings.Split(getEnv("KAFKA_BROKERS", "localhost:9092"), ",")

	// --- Redis ---
	redisAddr := getEnv("REDIS_ADDR", "localhost:6379")
	redisPassword := os.Getenv("REDIS_PASSWORD")

	rdb, err := redispkg.NewClient(redispkg.Config{
		Addr:     redisAddr,
		Password: redisPassword,
	}, logger.Named("redis"))
	if err != nil {
		logger.Fatal("redis connection failed", zap.Error(err))
	}
	defer rdb.Close()

	// --- Service ---
	svc := smssender.NewService(smppConfig, poolConfig, kafkaBrokers, rdb, logger)

	errCh := make(chan error, 1)
	go func() {
		errCh <- svc.Start(context.Background())
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("received signal", zap.String("signal", sig.String()))
	case err := <-errCh:
		logger.Error("service error", zap.Error(err))
	}

	svc.Close()
	logger.Info("shutdown complete")
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
