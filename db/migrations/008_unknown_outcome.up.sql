-- 008: unknown delivery outcomes.
--
-- * card_execution_states.counter: the CNTR of the step's command packet, so
--   that a resend, also after a restart, is the same packet.
-- * may_have_run: the messages of earlier attempts of the step that may have
--   reached the card, separated by commas.
-- * Card status "unknown": the command may have run on the card and nothing
--   confirmed it. The view gets a count for it.
--
-- Let running campaigns finish before this upgrade: the counter of a command
-- that is under way is not known afterwards, and its resend gets a new one.

ALTER TABLE card_execution_states
    ADD COLUMN counter      BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN may_have_run TEXT    NOT NULL DEFAULT '';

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
