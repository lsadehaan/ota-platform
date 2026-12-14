package geo

import (
	"context"
	"database/sql"
	"fmt"
)

// The campaign globe is optional and off by default (engine_settings.
// campaign_globe). Off, none of its work runs: the two triggers that queue
// changed cards do not exist, the queue is empty, the engine runs no projector
// and no simulator, and the API answers that the globe is off. In the lab
// chain the globe cost 5 to 8 per cent of the campaign throughput
// (docs/campaign-globe.md).

// Each trigger with its table, as migration 009 created them.
var triggers = []struct{ name, table, create string }{
	{"card_execution_states_geo", "card_execution_states", `CREATE TRIGGER card_execution_states_geo AFTER INSERT ON card_execution_states
		REFERENCING NEW TABLE AS new_states
		FOR EACH STATEMENT EXECUTE FUNCTION campaign_geo_enqueue_states()`},
	{"message_history_geo", "message_history", `CREATE TRIGGER message_history_geo AFTER INSERT OR UPDATE OF serving_node ON message_history
		FOR EACH ROW WHEN (NEW.serving_node IS NOT NULL)
		EXECUTE FUNCTION campaign_geo_enqueue_message()`},
}

// Execer is the transaction TurnOn and TurnOff run in (a *sql.Tx, or the
// connection of a gorm transaction).
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Stored reads whether the globe is on in the database.
func Stored(ctx context.Context, db *sql.DB) (bool, error) {
	var on bool
	err := db.QueryRowContext(ctx, "SELECT campaign_globe FROM engine_settings WHERE id = 1").Scan(&on)
	return on, err
}

// TurnOn turns the globe on inside tx (which also stores the setting): it
// creates the triggers and rebuilds the projection of every real campaign
// from the current card states. The triggers come first: their locks keep new
// card states out until the commit, so no change falls between the rebuild
// and the triggers. The projector works the queue off after the commit.
func TurnOn(ctx context.Context, tx Execer) error {
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '15s'"); err != nil {
		return err
	}
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+t.name+" ON "+t.table); err != nil {
			return fmt.Errorf("trigger %s: %w", t.name, err)
		}
		if _, err := tx.ExecContext(ctx, t.create); err != nil {
			return fmt.Errorf("trigger %s: %w", t.name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `TRUNCATE campaign_geo_queue, campaign_card_geo, campaign_geo_cells,
		campaign_geo_regions, campaign_geo_totals`); err != nil {
		return fmt.Errorf("clear the projection: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO campaign_geo_queue (campaign_id, card_id)
		SELECT DISTINCT campaign_id, card_id FROM card_execution_states`); err != nil {
		return fmt.Errorf("queue the cards: %w", err)
	}
	return nil
}

// TurnOff turns the globe off inside tx: it drops the triggers, empties the
// queue and pauses running simulations.
func TurnOff(ctx context.Context, tx Execer) error {
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '15s'"); err != nil {
		return err
	}
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+t.name+" ON "+t.table); err != nil {
			return fmt.Errorf("trigger %s: %w", t.name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, "TRUNCATE campaign_geo_queue"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE simulations SET status = 'paused' WHERE status = 'running'")
	return err
}
