CREATE OR REPLACE VIEW campaign_stats AS
SELECT campaign_id,
       count(*)                                                                 AS total,
       count(*) FILTER (WHERE status IN ('pending', 'activating'))              AS pending,
       count(*) FILTER (WHERE status = 'queued')                                AS queued,
       count(*) FILTER (WHERE status IN ('in_progress', 'awaiting_dlr', 'awaiting_mo',
                                         'awaiting_session', 'in_session'))     AS in_progress,
       count(*) FILTER (WHERE status = 'completed')                             AS completed,
       count(*) FILTER (WHERE status = 'failed')                                AS failed,
       count(*) FILTER (WHERE status = 'skipped')                               AS skipped,
       count(*) FILTER (WHERE status = 'unknown')                               AS unknown
FROM campaign_card_latest
GROUP BY campaign_id;
ALTER TABLE card_execution_states DROP CONSTRAINT IF EXISTS card_execution_states_status_check;
UPDATE card_execution_states SET status = 'awaiting_mo' WHERE status = 'awaiting_por';
