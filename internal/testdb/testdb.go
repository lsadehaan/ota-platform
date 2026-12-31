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
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ota-platform/internal/migrate"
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

// Through gives the test a database of its own, migrated up to and with the
// step last, to test the step after it.
func Through(t testing.TB, last string) *gorm.DB {
	t.Helper()
	main := DB(t)
	name := "ota_step_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := main.Exec("CREATE DATABASE " + name).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := main.Exec("DROP DATABASE " + name + " WITH (FORCE)").Error; err != nil {
			t.Error(err)
		}
	})
	u, err := url.Parse(os.Getenv(EnvURL))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	database, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s, err := database.DB(); err == nil {
			_ = s.Close()
		}
	})
	if err := migrate.Through(context.Background(), database, migrate.Env{}, last); err != nil {
		t.Fatal(err)
	}
	return database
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
	return migrate.Through(context.Background(), database, migrate.Env{}, "")
}

// Totals writes the campaign's totals from its card states, for a test that
// made the states itself.
func Totals(t testing.TB, database *gorm.DB, campaign string) {
	t.Helper()
	for _, sql := range []string{
		`DELETE FROM campaign_totals WHERE campaign_id = ?`,
		`INSERT INTO campaign_totals (campaign_id, card_group, pending, queued, in_progress, completed, failed, unknown, skipped)
		SELECT campaign_id, card_group, count(*) FILTER (WHERE status = 'pending'), count(*) FILTER (WHERE status = 'queued'),
		       count(*) FILTER (WHERE status LIKE 'awaiting%' OR status = 'in_session'), count(*) FILTER (WHERE status = 'completed'),
		       count(*) FILTER (WHERE status = 'failed'), count(*) FILTER (WHERE status = 'unknown'), count(*) FILTER (WHERE status = 'skipped')
		FROM campaign_cards(?, '-infinity') GROUP BY 1, 2`,
	} {
		if err := database.Exec(sql, campaign).Error; err != nil {
			t.Fatal(err)
		}
	}
}
