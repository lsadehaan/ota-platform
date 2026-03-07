package otamanager

import (
	"go.uber.org/zap"

	kafkapkg "ota-platform/internal/kafka"
)

const sendSMSTopic = "send-sms"

// NewSendSMSProducer creates a Kafka producer configured for the send-sms topic.
func NewSendSMSProducer(brokers []string, logger *zap.Logger) *kafkapkg.Producer {
	return kafkapkg.NewProducer(brokers, sendSMSTopic, logger)
}
