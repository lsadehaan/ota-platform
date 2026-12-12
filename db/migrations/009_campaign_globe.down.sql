DROP TABLE IF EXISTS simulation_geo_totals, simulation_geo_regions, simulation_geo_cells, simulation_sims, simulations;
DROP TRIGGER IF EXISTS message_history_geo ON message_history;
DROP TRIGGER IF EXISTS card_execution_states_geo ON card_execution_states;
DROP FUNCTION IF EXISTS campaign_geo_enqueue_message();
DROP FUNCTION IF EXISTS campaign_geo_enqueue_states();
DROP TABLE IF EXISTS campaign_geo_queue, campaign_geo_totals, campaign_geo_regions, campaign_geo_cells,
    campaign_card_geo, card_locations, location_cells, location_switches;
DROP SEQUENCE IF EXISTS geo_change_seq;
ALTER TABLE message_history DROP COLUMN IF EXISTS serving_node;
