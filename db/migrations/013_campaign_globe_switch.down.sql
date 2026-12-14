DROP TRIGGER IF EXISTS card_execution_states_geo ON card_execution_states;
CREATE TRIGGER card_execution_states_geo AFTER INSERT ON card_execution_states
    REFERENCING NEW TABLE AS new_states
    FOR EACH STATEMENT EXECUTE FUNCTION campaign_geo_enqueue_states();
DROP TRIGGER IF EXISTS message_history_geo ON message_history;
CREATE TRIGGER message_history_geo AFTER INSERT OR UPDATE OF serving_node ON message_history
    FOR EACH ROW WHEN (NEW.serving_node IS NOT NULL)
    EXECUTE FUNCTION campaign_geo_enqueue_message();
ALTER TABLE engine_settings DROP COLUMN IF EXISTS campaign_globe;
