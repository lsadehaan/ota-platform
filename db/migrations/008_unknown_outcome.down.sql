DROP VIEW campaign_stats;
CREATE VIEW campaign_stats AS
SELECT campaign_id,
       count(*)                                                                 AS total,
       count(*) FILTER (WHERE status IN ('pending', 'activating'))              AS pending,
       count(*) FILTER (WHERE status = 'queued')                                AS queued,
       count(*) FILTER (WHERE status IN ('in_progress', 'awaiting_dlr', 'awaiting_mo',
                                         'awaiting_session', 'in_session'))     AS in_progress,
       count(*) FILTER (WHERE status = 'completed')                             AS completed,
       count(*) FILTER (WHERE status = 'failed')                                AS failed,
       count(*) FILTER (WHERE status = 'skipped')                               AS skipped
FROM campaign_card_latest
GROUP BY campaign_id;
UPDATE card_execution_states SET status = 'failed' WHERE status = 'unknown';
ALTER TABLE card_execution_states DROP COLUMN counter, DROP COLUMN may_have_run;
