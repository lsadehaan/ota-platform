-- 015: one name per card status, the same in the database, the engine and the API.
--
-- * awaiting_mo is renamed awaiting_por, the API's name for it.
-- * in_progress was written by engines before migration 005 right after a
--   command was sent, while the engine itself held the card as awaiting_dlr.
-- * activating meant that nothing was sent yet: the card is pending.
-- * The CHECK refuses any other status, so that an engine that still writes an
--   old name fails instead of adding rows nothing counts.
--
-- Stop every engine before this upgrade. Rows only change their status: none
-- is added or removed. A card of a running campaign that was left in_progress
-- is from now on timed out like any other card waiting for its receipt.
UPDATE card_execution_states SET status = CASE status
        WHEN 'awaiting_mo' THEN 'awaiting_por'
        WHEN 'in_progress' THEN 'awaiting_dlr'
        WHEN 'activating'  THEN 'pending'
    END
WHERE status IN ('awaiting_mo', 'in_progress', 'activating');

ALTER TABLE card_execution_states ADD CONSTRAINT card_execution_states_status_check
    CHECK (status IN ('pending', 'queued', 'awaiting_dlr', 'awaiting_por', 'awaiting_session', 'in_session',
                      'completed', 'failed', 'unknown', 'skipped'));

CREATE OR REPLACE VIEW campaign_stats AS
SELECT campaign_id,
       count(*)                                                                 AS total,
       count(*) FILTER (WHERE status = 'pending')                               AS pending,
       count(*) FILTER (WHERE status = 'queued')                                AS queued,
       count(*) FILTER (WHERE status IN ('awaiting_dlr', 'awaiting_por',
                                         'awaiting_session', 'in_session'))     AS in_progress,
       count(*) FILTER (WHERE status = 'completed')                             AS completed,
       count(*) FILTER (WHERE status = 'failed')                                AS failed,
       count(*) FILTER (WHERE status = 'skipped')                               AS skipped,
       count(*) FILTER (WHERE status = 'unknown')                               AS unknown
FROM campaign_card_latest
GROUP BY campaign_id;
