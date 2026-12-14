-- 013: the campaign globe is optional and off by default (geo/switch.go). Off,
-- none of its work runs: the two triggers that queue changed cards are
-- dropped, the queue is empty and running simulations pause. Turning it on in
-- the settings creates the triggers again and rebuilds the projection.
ALTER TABLE engine_settings ADD COLUMN campaign_globe BOOLEAN NOT NULL DEFAULT false;
DROP TRIGGER IF EXISTS card_execution_states_geo ON card_execution_states;
DROP TRIGGER IF EXISTS message_history_geo ON message_history;
TRUNCATE campaign_geo_queue;
UPDATE simulations SET status = 'paused' WHERE status = 'running';
