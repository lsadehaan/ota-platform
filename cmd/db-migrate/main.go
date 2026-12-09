package main

import (
	"context"
	"fmt"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/bootstrap"
	"ota-platform/internal/keystore"
	"ota-platform/internal/migrate"
)

func main() {
	logger := bootstrap.NewLogger()
	defer func() { _ = logger.Sync() }()

	db := bootstrap.MustGormDB(logger)
	if err := db.Exec(`CREATE EXTENSION IF NOT EXISTS "pg_stat_statements"`).Error; err != nil {
		logger.Fatal("failed to ensure pg_stat_statements extension", zap.Error(err))
	}
	cfg, err := keystore.ConfigFromEnv()
	if err != nil {
		logger.Fatal("key store configuration", zap.Error(err))
	}
	env := migrate.Env{Logger: logger}
	if len(cfg.MasterKey) > 0 || (cfg.Wrapper != "" && cfg.Wrapper != "software") {
		env.Keys = func(tx *gorm.DB) (*keystore.Store, error) { return keystore.Open(cfg, tx) }
	}
	if err := migrate.Up(context.Background(), db, env); err != nil {
		logger.Fatal("migration failed", zap.Error(err))
	}
	fmt.Println("migrations applied")
}
