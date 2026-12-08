// Package testdb gives database tests a freshly migrated Postgres/TimescaleDB.
//
// Set TEST_DATABASE_URL (e.g. postgres://ota:ota@127.0.0.1:5432/ota_test?sslmode=disable)
// to run them. Main drops the schema's own tables and views, applies
// db/migrations and holds an advisory lock for the whole package run, so test
// packages sharing one database run one after the other. Without the variable
// the database tests skip (CI sets it, and a skipped test fails CI).
package testdb

import (
	"context"
	"fmt"
	"os"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	migrations "ota-platform/db/migrations"
)

// EnvURL names the variable holding the test database URL.
const EnvURL = "TEST_DATABASE_URL"

const lockID = 74001

var db *gorm.DB

// Main runs the package's tests. Call it from TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }
func Main(m *testing.M) int {
	dsn := os.Getenv(EnvURL)
	if dsn == "" {
		return m.Run()
	}
	ctx := context.Background()
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		fmt.Fprintln(os.Stderr, "open test database:", err)
		return 1
	}
	sqlDB, err := database.DB()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = sqlDB.Close() }()
	lock, err := sqlDB.Conn(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = lock.Close() }()
	if _, err := lock.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID); err != nil {
		fmt.Fprintln(os.Stderr, "advisory lock:", err)
		return 1
	}
	if err := resetSchema(database); err != nil {
		fmt.Fprintln(os.Stderr, "reset schema:", err)
		return 1
	}
	db = database
	return m.Run()
}

// DB returns the migrated test database, or skips the test when
// TEST_DATABASE_URL is not set.
func DB(t testing.TB) *gorm.DB {
	t.Helper()
	if db == nil {
		t.Skip(EnvURL + " is not set")
	}
	return db
}

// resetSchema drops the views and tables of public (not those of extensions)
// and applies the embedded migrations.
func resetSchema(database *gorm.DB) error {
	notExtension := "NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')"
	var views, tables []string
	if err := database.Raw(`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind = 'v' AND ` + notExtension).Scan(&views).Error; err != nil {
		return err
	}
	for _, v := range views {
		if err := database.Exec(`DROP VIEW IF EXISTS "` + v + `" CASCADE`).Error; err != nil {
			return err
		}
	}
	if err := database.Raw(`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND ` + notExtension).Scan(&tables).Error; err != nil {
		return err
	}
	for _, t := range tables {
		if err := database.Exec(`DROP TABLE IF EXISTS "` + t + `" CASCADE`).Error; err != nil {
			return err
		}
	}
	files, err := migrations.UpFiles()
	if err != nil {
		return err
	}
	for _, name := range files {
		sql, err := migrations.Files.ReadFile(name)
		if err != nil {
			return err
		}
		if err := database.Exec(string(sql)).Error; err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}
