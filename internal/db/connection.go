package db

import (
	"fmt"
	"log"
	"os"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ota-platform/internal/config"
)

// Connect opens a GORM connection to a PostgreSQL database using the provided
// connection string (DSN). It configures connection pooling defaults and returns
// the ready-to-use *gorm.DB handle.
func Connect(databaseURL string) (*gorm.DB, error) {
	e := &config.Env{}
	maxOpen, maxIdle := e.Int("DB_MAX_OPEN_CONNS", 25), e.Int("DB_MAX_IDLE_CONNS", 10)
	connMaxLifetime := e.Duration("DB_CONN_MAX_LIFETIME_MIN", 30, time.Minute)
	connMaxIdleTime := e.Duration("DB_CONN_MAX_IDLE_TIME_MIN", 5, time.Minute)
	if err := e.Err(); err != nil {
		return nil, err
	}

	gormLogger := logger.New(
		log.New(os.Stdout, "\r\n", log.LstdFlags),
		logger.Config{
			SlowThreshold:             200 * time.Millisecond,
			LogLevel:                  logger.Warn,
			IgnoreRecordNotFoundError: true,
			Colorful:                  true,
		},
	)

	db, err := gorm.Open(postgres.Open(databaseURL), &gorm.Config{
		Logger:                                   gormLogger,
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}

	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(connMaxLifetime)
	sqlDB.SetConnMaxIdleTime(connMaxIdleTime)

	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	return db, nil
}
