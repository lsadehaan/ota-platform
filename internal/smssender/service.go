package smssender

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	kafkapkg "ota-platform/internal/kafka"
	redispkg "ota-platform/internal/redis"
	"ota-platform/internal/smpp"
	"ota-platform/pkg/hexutil"
)

const (
	sendSMSTopic    = "send-sms"
	cardEventsTopic = "card-events"
	consumerGroup   = "sms-sender"
)

// Service consumes from the send-sms Kafka topic, submits SMS messages via SMPP pool,
// and produces card events back to Kafka for DLR/MO processing.
type Service struct {
	smppPool      *smpp.Pool
	consumer      *kafkapkg.Consumer
	eventProducer *kafkapkg.Producer // publishes to card-events topic
	redis         *redispkg.Client
	logger        *zap.Logger
}

func NewService(smppConfig smpp.Config, poolConfig smpp.PoolConfig, kafkaBrokers []string, rdb *redispkg.Client, logger *zap.Logger) *Service {
	s := &Service{
		redis:  rdb,
		logger: logger,
	}

	// Create Kafka producer for card-events topic
	s.eventProducer = kafkapkg.NewProducer(kafkaBrokers, cardEventsTopic, logger.Named("event-producer"))

	// Create SMPP pool with deliver handler
	handler := func(sourceAddr string, destAddr string, esmClass byte, payload []byte) {
		ctx := context.Background()

		if smpp.IsDLR(esmClass) {
			s.handleDLR(ctx, sourceAddr, payload)
		} else {
			s.handleMO(ctx, sourceAddr, destAddr, payload)
		}
	}

	s.smppPool = smpp.NewPool(smppConfig, poolConfig, handler, logger.Named("smpp-pool"))

	// Create Kafka consumer for send-sms topic
	s.consumer = kafkapkg.NewConsumer(
		kafkaBrokers, sendSMSTopic, consumerGroup,
		s.handleSendSMS, logger.Named("send-sms-consumer"),
	)

	return s
}

func (s *Service) Start(ctx context.Context) error {
	if err := s.smppPool.Connect(ctx); err != nil {
		return fmt.Errorf("connect SMPP pool: %w", err)
	}
	s.logger.Info("SMPP pool connected", zap.Int("active", s.smppPool.ActiveConnections()))

	if err := s.consumer.Start(ctx); err != nil {
		return fmt.Errorf("kafka consumer: %w", err)
	}
	return nil
}

func (s *Service) handleSendSMS(ctx context.Context, key []byte, value []byte) error {
	var msg kafkapkg.SendSMSMessage
	if err := json.Unmarshal(value, &msg); err != nil {
		return fmt.Errorf("unmarshal SendSMSMessage: %w", err)
	}

	s.logger.Info("processing send-sms",
		zap.String("msg_id", msg.MsgID),
		zap.String("msisdn", msg.MSISDN),
		zap.Int("parts", len(msg.Parts)),
	)

	for i, part := range msg.Parts {
		payload, err := hexutil.Decode(part.Payload)
		if err != nil {
			return fmt.Errorf("decode hex part %d: %w", part.Sequence, err)
		}

		req := &smpp.SubmitRequest{
			MSISDN:      msg.MSISDN,
			DestTON:     msg.TON,
			DestNPI:     msg.NPI,
			ESMClass:    msg.ESMClass,
			ProtocolID:  msg.ProtocolID,
			DataCoding:  msg.DataCoding,
			Payload:     payload,
			RegisterDLR: true,
		}

		// Submit via pool (blocks if all windows full = back-pressure)
		resp, err := s.smppPool.Submit(req)
		if err != nil {
			return fmt.Errorf("submit part %d: %w", part.Sequence, err)
		}
		if resp.Error != nil {
			return fmt.Errorf("submit part %d error: %w", part.Sequence, resp.Error)
		}

		// Store SMPP correlation in Redis (replaces sync.Map)
		s.redis.StoreSMPPCorrelation(ctx, resp.MessageID, &redispkg.SMPPMapping{
			MsgID:      msg.MsgID,
			CampaignID: msg.CampaignID,
			CardID:     msg.CardID,
			MSISDN:     msg.MSISDN,
		})

		s.logger.Info("SMPP submit ok",
			zap.String("msg_id", msg.MsgID),
			zap.String("smpp_id", resp.MessageID),
			zap.Int("part", i+1),
			zap.Int("total", len(msg.Parts)),
		)
	}
	return nil
}

func (s *Service) handleDLR(ctx context.Context, sourceAddr string, payload []byte) {
	receipt := smpp.ParseDLRReceipt(string(payload))
	if receipt == nil {
		s.logger.Warn("failed to parse DLR receipt", zap.String("payload", string(payload)))
		return
	}

	errorCode := 0
	if receipt.ErrorCode != "" {
		if parsed, err := strconv.Atoi(receipt.ErrorCode); err == nil {
			errorCode = parsed
		}
	}

	// Look up internal msg_id from Redis
	var msgID, campaignID, cardID string
	mapping, err := s.redis.LoadSMPPCorrelation(ctx, receipt.MessageID)
	if err != nil {
		s.logger.Warn("Redis correlation lookup failed", zap.Error(err))
	}
	if mapping != nil {
		msgID = mapping.MsgID
		campaignID = mapping.CampaignID
		cardID = mapping.CardID
	}

	if cardID == "" {
		s.logger.Warn("no correlation found for DLR",
			zap.String("smpp_id", receipt.MessageID),
			zap.String("status", receipt.Status),
		)
		return // can't route without card_id
	}

	// Publish as CardEvent to card-events topic
	event := kafkapkg.CardEvent{
		Type:          "card.dlr_received",
		EventID:       uuid.New().String(),
		CardID:        cardID,
		CampaignID:    campaignID,
		MsgID:         msgID,
		SMPPMessageID: receipt.MessageID,
		DLRStatus:     receipt.Status,
		ErrorCode:     errorCode,
		Timestamp:     time.Now(),
	}

	if err := s.eventProducer.Publish(ctx, cardID, event); err != nil {
		s.logger.Error("failed to publish DLR event", zap.Error(err))
	}
}

func (s *Service) handleMO(ctx context.Context, sourceAddr, destAddr string, payload []byte) {
	// For MO, we don't have a direct card_id from SMPP.
	// Use source MSISDN as the key — the card worker will resolve the card.
	event := kafkapkg.CardEvent{
		Type:         "card.mo_received",
		EventID:      uuid.New().String(),
		SourceMSISDN: sourceAddr,
		PayloadHex:   hex.EncodeToString(payload),
		Timestamp:    time.Now(),
	}

	// Key by source MSISDN for partition routing
	if err := s.eventProducer.Publish(ctx, sourceAddr, event); err != nil {
		s.logger.Error("failed to publish MO event", zap.Error(err))
	}
}

func (s *Service) Close() {
	s.logger.Info("shutting down SMS sender")
	if err := s.consumer.Close(); err != nil {
		s.logger.Error("close consumer", zap.Error(err))
	}
	if err := s.smppPool.Close(); err != nil {
		s.logger.Error("close SMPP pool", zap.Error(err))
	}
	if err := s.eventProducer.Close(); err != nil {
		s.logger.Error("close event producer", zap.Error(err))
	}
}
