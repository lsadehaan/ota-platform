// Package migrate applies the schema: the SQL files of db/migrations and the
// Go steps that need more than SQL (moving plaintext card keys into the
// encrypted key store needs the master key). Steps run in name order, each
// in its own transaction, recorded in schema_migrations.
package migrate

import (
	"context"
	"fmt"
	"sort"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	migrations "ota-platform/db/migrations"
	"ota-platform/internal/keystore"
)

// Env is what Go steps may need.
type Env struct {
	// Keys opens the key store on the step's transaction; nil when no
	// master key is configured (a step that needs one then fails).
	Keys   func(tx *gorm.DB) (*keystore.Store, error)
	Logger *zap.Logger
}

// Step is one migration: SQL or Go.
type Step struct {
	Name string
	SQL  string
	Run  func(ctx context.Context, tx *gorm.DB, env Env) error
}

// goSteps are named to sort right after the SQL file they complete.
var goSteps = []Step{
	{Name: "006_keystore_encrypt", Run: encryptCardKeys},
}

// Steps returns every step in order.
func Steps() ([]Step, error) {
	files, err := migrations.UpFiles()
	if err != nil {
		return nil, err
	}
	steps := make([]Step, 0, len(files)+len(goSteps))
	for _, f := range files {
		b, err := migrations.Files.ReadFile(f)
		if err != nil {
			return nil, err
		}
		steps = append(steps, Step{Name: f, SQL: string(b)})
	}
	steps = append(steps, goSteps...)
	sort.SliceStable(steps, func(i, j int) bool { return steps[i].Name < steps[j].Name })
	return steps, nil
}

func (s Step) apply(ctx context.Context, tx *gorm.DB, env Env) error {
	if s.Run != nil {
		return s.Run(ctx, tx, env)
	}
	return tx.Exec(s.SQL).Error
}

type appliedMigration struct {
	Name      string    `gorm:"column:name;primaryKey"`
	AppliedAt time.Time `gorm:"column:applied_at;autoCreateTime"`
}

func (appliedMigration) TableName() string { return "schema_migrations" }

// Up applies the steps not yet recorded in schema_migrations.
func Up(ctx context.Context, db *gorm.DB, env Env) error {
	log := env.Logger
	if log == nil {
		log = zap.NewNop()
	}
	if err := db.WithContext(ctx).AutoMigrate(&appliedMigration{}); err != nil {
		return fmt.Errorf("prepare migration table: %w", err)
	}
	steps, err := Steps()
	if err != nil {
		return err
	}
	for _, s := range steps {
		var count int64
		if err := db.WithContext(ctx).Model(&appliedMigration{}).Where("name = ?", s.Name).Count(&count).Error; err != nil {
			return fmt.Errorf("%s: check state: %w", s.Name, err)
		}
		if count > 0 {
			continue
		}
		done, err := looksApplied(ctx, db, s.Name)
		if err != nil {
			return fmt.Errorf("%s: inspect schema: %w", s.Name, err)
		}
		if done {
			log.Warn("migration appears already applied; recording it", zap.String("step", s.Name))
			if err := db.WithContext(ctx).Create(&appliedMigration{Name: s.Name}).Error; err != nil {
				return err
			}
			continue
		}
		log.Info("applying migration", zap.String("step", s.Name))
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := s.apply(ctx, tx, env); err != nil {
				return err
			}
			return tx.Create(&appliedMigration{Name: s.Name}).Error
		}); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	return nil
}

// Through applies the steps up to and with last ("": all) to an empty schema,
// without recording them (tests).
func Through(ctx context.Context, db *gorm.DB, env Env, last string) error {
	steps, err := Steps()
	if err != nil {
		return err
	}
	for _, s := range steps {
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return s.apply(ctx, tx, env) }); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
		if s.Name == last {
			break
		}
	}
	return nil
}

// looksApplied recognises a schema created before schema_migrations existed.
func looksApplied(ctx context.Context, db *gorm.DB, name string) (bool, error) {
	if name != "001_initial.up.sql" {
		return false, nil
	}
	for _, t := range []string{"profiles", "applications", "cards", "campaigns", "campaign_targets", "campaign_shards"} {
		var exists bool
		if err := db.WithContext(ctx).Raw("SELECT to_regclass(?) IS NOT NULL", t).Scan(&exists).Error; err != nil {
			return false, err
		}
		if !exists {
			return false, nil
		}
	}
	return true, nil
}
