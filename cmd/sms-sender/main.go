package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"go.uber.org/zap"

	"ota-platform/internal/smpp"
	"ota-platform/internal/smssender"
)

func main() {
	// 1. Initialize logger.
	logger, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Sync()

	// 2. Read SMPP config from environment.
	smppHost := os.Getenv("SMPP_HOST")
	if smppHost == "" {
		smppHost = "localhost"
	}

	smppPortStr := os.Getenv("SMPP_PORT")
	if smppPortStr == "" {
		smppPortStr = "2775"
	}
	smppPort, err := strconv.Atoi(smppPortStr)
	if err != nil {
		logger.Fatal("invalid SMPP_PORT", zap.String("value", smppPortStr), zap.Error(err))
	}

	smppSystemID := os.Getenv("SMPP_SYSTEM_ID")
	if smppSystemID == "" {
		smppSystemID = "smppclient"
	}

	smppPassword := os.Getenv("SMPP_PASSWORD")
	if smppPassword == "" {
		smppPassword = "password"
	}

	smppSourceAddr := os.Getenv("SMPP_SOURCE_ADDR")

	smppConfig := smpp.Config{
		Host:           smppHost,
		Port:           smppPort,
		SystemID:       smppSystemID,
		Password:       smppPassword,
		SystemType:     "",
		SourceAddr:     smppSourceAddr,
		SourceAddrTON:  0x05,
		SourceAddrNPI:  0x00,
		EnquireLinkSec: 30,
	}

	// 3. Read KAFKA_BROKERS from environment.
	kafkaBrokersStr := os.Getenv("KAFKA_BROKERS")
	if kafkaBrokersStr == "" {
		kafkaBrokersStr = "localhost:9092"
	}
	kafkaBrokers := strings.Split(kafkaBrokersStr, ",")

	// 4. Create and start SMS Sender service.
	svc := smssender.NewService(smppConfig, kafkaBrokers, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- svc.Start(ctx)
	}()

	logger.Info("sms-sender service starting",
		zap.String("smpp_host", smppHost),
		zap.Int("smpp_port", smppPort),
		zap.String("smpp_system_id", smppSystemID),
		zap.Strings("kafka_brokers", kafkaBrokers),
	)

	// 5. Wait for shutdown signal.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("received shutdown signal", zap.String("signal", sig.String()))
		cancel()
	case err := <-errCh:
		if err != nil {
			logger.Error("sms-sender service error", zap.Error(err))
		}
	}

	svc.Close()
	logger.Info("sms-sender shut down gracefully")
}
