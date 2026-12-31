package pgstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

// withPgx runs fn with a pgx connection from the pool (GORM's driver is pgx).
// Unlike database/sql, pgx takes Go slices as arrays: a batch of rows is one
// statement with one array per column.
func withPgx(ctx context.Context, database *gorm.DB, fn func(*pgx.Conn) error) error {
	sqlDB, err := database.DB()
	if err != nil {
		return fmt.Errorf("get sql.DB: %w", err)
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get conn: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return conn.Raw(func(driverConn any) error {
		return fn(driverConn.(*stdlib.Conn).Conn())
	})
}
