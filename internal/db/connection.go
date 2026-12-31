package db

import (
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ota-platform/internal/config"
)

// connConfig is the configuration of every connection of the engine. Postgres
// ends a transaction whose engine does nothing for 30 s: a frozen engine would
// keep its row locks, and the other engines would wait for them.
func connConfig(databaseURL string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "30s"
	return cfg, nil
}

// Connect opens a GORM connection to a PostgreSQL database using the provided
// connection string (DSN). It configures connection pooling defaults and returns
// the ready-to-use *gorm.DB handle.
func Connect(databaseURL string) (*gorm.DB, error) {
	e := &config.Env{}
	maxConns := e.Int("DB_MAX_OPEN_CONNS", 25)
	e.Removed("DB_MAX_IDLE_CONNS", "DB_MAX_OPEN_CONNS: idle connections stay open")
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

	cfg, err := connConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: stdlib.OpenDB(*cfg)}), &gorm.Config{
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

	sqlDB.SetMaxOpenConns(maxConns)
	// With fewer idle ones allowed, a busy engine closes and opens connections
	// all the time, and each new one is a new process of Postgres.
	sqlDB.SetMaxIdleConns(maxConns)
	sqlDB.SetConnMaxLifetime(connMaxLifetime)
	sqlDB.SetConnMaxIdleTime(connMaxIdleTime)

	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	return db, nil
}

// ConnectDurable opens conns connections on which a commit is on disk before
// it is reported (synchronous_commit=on). It fails on a server that does not
// write to disk at all (fsync=off).
func ConnectDurable(databaseURL string, conns int) (*gorm.DB, error) {
	cfg, err := connConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	cfg.RuntimeParams["synchronous_commit"] = "on"
	sqlDB := stdlib.OpenDB(*cfg)
	sqlDB.SetMaxOpenConns(conns)
	sqlDB.SetMaxIdleConns(conns)
	var fsync string
	if err := sqlDB.QueryRow("SHOW fsync").Scan(&fsync); err != nil {
		return nil, fmt.Errorf("connect for the card states: %w", err)
	}
	if fsync != "on" {
		return nil, errors.New("the database runs with fsync=off: after a crash a card could get a command twice. Set fsync=on")
	}
	return gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: logger.Discard})
}
