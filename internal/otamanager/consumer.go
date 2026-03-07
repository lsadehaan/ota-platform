package otamanager

import (
	"context"
	"encoding/json"

	"go.uber.org/zap"

	kafkapkg "ota-platform/internal/kafka"
)

const (
	dlrTopic     = "sms-dlr"
	moTopic      = "sms-mo"
	dlrGroupID   = "ota-campaign-dlr"
	moGroupID    = "ota-campaign-mo"
)

// ConsumerManager manages the DLR and MO Kafka consumers that feed into campaign processing.
type ConsumerManager struct {
	dlrConsumer *kafkapkg.Consumer
	moConsumer  *kafkapkg.Consumer
	campaign    *CampaignService
	logger      *zap.Logger
}

// NewConsumerManager creates a new ConsumerManager with DLR and MO consumers wired
// to the given CampaignService for processing delivery reports and mobile-originated responses.
func NewConsumerManager(brokers []string, campaignSvc *CampaignService, logger *zap.Logger) *ConsumerManager {
	cm := &ConsumerManager{
		campaign: campaignSvc,
		logger:   logger,
	}

	cm.dlrConsumer = kafkapkg.NewConsumer(
		brokers,
		dlrTopic,
		dlrGroupID,
		cm.handleDLR,
		logger.Named("dlr-consumer"),
	)

	cm.moConsumer = kafkapkg.NewConsumer(
		brokers,
		moTopic,
		moGroupID,
		cm.handleMO,
		logger.Named("mo-consumer"),
	)

	return cm
}

// Start launches both DLR and MO consumers in goroutines. They run until ctx is cancelled.
func (cm *ConsumerManager) Start(ctx context.Context) {
	go func() {
		if err := cm.dlrConsumer.Start(ctx); err != nil {
			cm.logger.Error("DLR consumer stopped with error", zap.Error(err))
		}
	}()

	go func() {
		if err := cm.moConsumer.Start(ctx); err != nil {
			cm.logger.Error("MO consumer stopped with error", zap.Error(err))
		}
	}()

	cm.logger.Info("consumer manager started DLR and MO consumers")
}

// Close shuts down both consumers.
func (cm *ConsumerManager) Close() {
	if err := cm.dlrConsumer.Close(); err != nil {
		cm.logger.Error("failed to close DLR consumer", zap.Error(err))
	}
	if err := cm.moConsumer.Close(); err != nil {
		cm.logger.Error("failed to close MO consumer", zap.Error(err))
	}
	cm.logger.Info("consumer manager closed")
}

// handleDLR deserializes a DLR Kafka message and delegates to CampaignService.ProcessDLR.
func (cm *ConsumerManager) handleDLR(ctx context.Context, key []byte, value []byte) error {
	var dlr kafkapkg.DLRMessage
	if err := json.Unmarshal(value, &dlr); err != nil {
		cm.logger.Error("failed to unmarshal DLR message",
			zap.String("key", string(key)),
			zap.Error(err),
		)
		return err
	}

	cm.logger.Debug("processing DLR",
		zap.String("msg_id", dlr.MsgID),
		zap.String("status", dlr.Status),
	)

	if err := cm.campaign.ProcessDLR(ctx, &dlr); err != nil {
		cm.logger.Error("failed to process DLR",
			zap.String("msg_id", dlr.MsgID),
			zap.Error(err),
		)
		return err
	}

	return nil
}

// handleMO deserializes an MO Kafka message and delegates to CampaignService.ProcessMO.
func (cm *ConsumerManager) handleMO(ctx context.Context, key []byte, value []byte) error {
	var mo kafkapkg.MOMessage
	if err := json.Unmarshal(value, &mo); err != nil {
		cm.logger.Error("failed to unmarshal MO message",
			zap.String("key", string(key)),
			zap.Error(err),
		)
		return err
	}

	cm.logger.Debug("processing MO",
		zap.String("source_msisdn", mo.SourceMSISDN),
	)

	if err := cm.campaign.ProcessMO(ctx, &mo); err != nil {
		cm.logger.Error("failed to process MO",
			zap.String("source_msisdn", mo.SourceMSISDN),
			zap.Error(err),
		)
		return err
	}

	return nil
}
