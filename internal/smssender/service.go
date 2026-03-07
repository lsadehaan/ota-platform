package smssender

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"go.uber.org/zap"

	kafkapkg "ota-platform/internal/kafka"
	"ota-platform/internal/smpp"
	"ota-platform/pkg/hexutil"
)

const (
	sendSMSTopic = "send-sms"
	dlrTopic     = "sms-dlr"
	moTopic      = "sms-mo"
	consumerGroup = "sms-sender"
)

// msgIDMapping stores the association between SMPP message IDs and our internal message IDs.
type msgIDMapping struct {
	msgID      string
	campaignID string
	cardID     string
	msisdn     string
}

// Service consumes from the send-sms Kafka topic, submits SMS messages via SMPP,
// and produces DLR and MO messages back to Kafka.
type Service struct {
	smppClient  *smpp.Client
	consumer    *kafkapkg.Consumer
	dlrProducer *kafkapkg.Producer
	moProducer  *kafkapkg.Producer
	logger      *zap.Logger
}

// NewService creates a new SMS Sender service. It sets up the SMPP client with a
// DeliverHandler that distinguishes DLR from MO messages and produces them to the
// appropriate Kafka topics.
func NewService(smppConfig smpp.Config, kafkaBrokers []string, logger *zap.Logger) *Service {
	s := &Service{
		logger: logger,
	}

	// Create Kafka producers for DLR and MO topics.
	s.dlrProducer = kafkapkg.NewProducer(kafkaBrokers, dlrTopic, logger.Named("dlr-producer"))
	s.moProducer = kafkapkg.NewProducer(kafkaBrokers, moTopic, logger.Named("mo-producer"))

	// Create SMPP client with a DeliverHandler that routes incoming deliver_sm PDUs.
	handler := func(sourceAddr string, destAddr string, esmClass byte, payload []byte) {
		ctx := context.Background()

		if smpp.IsDLR(esmClass) {
			// This is a delivery report.
			receipt := smpp.ParseDLRReceipt(string(payload))
			if receipt == nil {
				s.logger.Warn("received DLR but failed to parse receipt",
					zap.String("source", sourceAddr),
					zap.String("payload", string(payload)),
				)
				return
			}

			errorCode := 0
			if receipt.ErrorCode != "" {
				if parsed, err := strconv.Atoi(receipt.ErrorCode); err == nil {
					errorCode = parsed
				}
			}

			dlrMsg := kafkapkg.DLRMessage{
				MsgID:         "", // Will be correlated by SMPP message ID on the consumer side
				SMPPMessageID: receipt.MessageID,
				Status:        receipt.Status,
				ErrorCode:     errorCode,
				Timestamp:     time.Now(),
			}

			if err := s.dlrProducer.Publish(ctx, receipt.MessageID, dlrMsg); err != nil {
				s.logger.Error("failed to publish DLR to kafka",
					zap.String("smpp_message_id", receipt.MessageID),
					zap.Error(err),
				)
			} else {
				s.logger.Info("published DLR",
					zap.String("smpp_message_id", receipt.MessageID),
					zap.String("status", receipt.Status),
				)
			}
		} else {
			// This is a mobile-originated message.
			moMsg := kafkapkg.MOMessage{
				SourceMSISDN: sourceAddr,
				DestMSISDN:   destAddr,
				PayloadHex:   hex.EncodeToString(payload),
				Timestamp:    time.Now(),
			}

			if err := s.moProducer.Publish(ctx, sourceAddr, moMsg); err != nil {
				s.logger.Error("failed to publish MO to kafka",
					zap.String("source_msisdn", sourceAddr),
					zap.Error(err),
				)
			} else {
				s.logger.Info("published MO",
					zap.String("source_msisdn", sourceAddr),
					zap.Int("payload_len", len(payload)),
				)
			}
		}
	}

	s.smppClient = smpp.NewClient(smppConfig, handler, logger.Named("smpp"))

	// Create Kafka consumer for the send-sms topic.
	s.consumer = kafkapkg.NewConsumer(
		kafkaBrokers,
		sendSMSTopic,
		consumerGroup,
		s.handleSendSMS,
		logger.Named("send-sms-consumer"),
	)

	return s
}

// Start connects the SMPP client and starts consuming from the send-sms Kafka topic.
// It blocks until the context is cancelled.
func (s *Service) Start(ctx context.Context) error {
	// Connect to the SMSC via SMPP.
	if err := s.smppClient.Connect(ctx); err != nil {
		return fmt.Errorf("connect SMPP: %w", err)
	}
	s.logger.Info("SMPP client connected")

	// Start consuming from the send-sms topic. This blocks until ctx is done.
	if err := s.consumer.Start(ctx); err != nil {
		return fmt.Errorf("kafka consumer: %w", err)
	}

	return nil
}

// handleSendSMS is the Kafka message handler for the send-sms topic. It unmarshals
// a SendSMSMessage, decodes each part's hex payload, and submits them via SMPP.
func (s *Service) handleSendSMS(ctx context.Context, key []byte, value []byte) error {
	var msg kafkapkg.SendSMSMessage
	if err := json.Unmarshal(value, &msg); err != nil {
		s.logger.Error("failed to unmarshal SendSMSMessage",
			zap.String("key", string(key)),
			zap.Error(err),
		)
		return fmt.Errorf("unmarshal SendSMSMessage: %w", err)
	}

	s.logger.Info("processing send-sms message",
		zap.String("msg_id", msg.MsgID),
		zap.String("msisdn", msg.MSISDN),
		zap.Int("parts", len(msg.Parts)),
	)

	for i, part := range msg.Parts {
		// Decode the hex-encoded payload.
		payload, err := hexutil.Decode(part.Payload)
		if err != nil {
			s.logger.Error("failed to decode hex payload",
				zap.String("msg_id", msg.MsgID),
				zap.Int("part", part.Sequence),
				zap.Error(err),
			)
			return fmt.Errorf("decode hex payload for part %d: %w", part.Sequence, err)
		}

		// Build the SMPP submit request with OTA-appropriate fields.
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

		// Submit via SMPP.
		resp, err := s.smppClient.Submit(req)
		if err != nil {
			s.logger.Error("SMPP submit failed",
				zap.String("msg_id", msg.MsgID),
				zap.Int("part", part.Sequence),
				zap.Error(err),
			)
			return fmt.Errorf("submit part %d via SMPP: %w", part.Sequence, err)
		}

		if resp.Error != nil {
			s.logger.Error("SMPP submit returned error",
				zap.String("msg_id", msg.MsgID),
				zap.Int("part", part.Sequence),
				zap.Error(resp.Error),
			)
			return fmt.Errorf("submit part %d error: %w", part.Sequence, resp.Error)
		}

		s.logger.Info("SMPP submit successful",
			zap.String("msg_id", msg.MsgID),
			zap.String("smpp_message_id", resp.MessageID),
			zap.Int("part", i+1),
			zap.Int("total_parts", len(msg.Parts)),
			zap.String("msisdn", msg.MSISDN),
			zap.Int("payload_len", len(payload)),
		)
	}

	return nil
}

// Close shuts down the SMPP client, Kafka consumer, and producers.
func (s *Service) Close() {
	s.logger.Info("shutting down SMS sender service")

	if err := s.consumer.Close(); err != nil {
		s.logger.Error("failed to close kafka consumer", zap.Error(err))
	}

	if err := s.smppClient.Close(); err != nil {
		s.logger.Error("failed to close SMPP client", zap.Error(err))
	}

	if err := s.dlrProducer.Close(); err != nil {
		s.logger.Error("failed to close DLR producer", zap.Error(err))
	}

	if err := s.moProducer.Close(); err != nil {
		s.logger.Error("failed to close MO producer", zap.Error(err))
	}

	s.logger.Info("SMS sender service shut down")
}
