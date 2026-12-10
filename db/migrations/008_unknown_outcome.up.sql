-- 008: unknown delivery outcomes.
--
-- * card_execution_states.counter: the CNTR of the step's command packet, so
--   that a resend, also after a restart, is the same packet.
-- * may_have_run: an earlier attempt of the step may have reached the card.
-- * Card status "unknown": the command may have run on the card and nothing
--   confirmed it. The view gets a count for it.

ALTER TABLE card_execution_states
    ADD COLUMN counter      BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN may_have_run BOOLEAN NOT NULL DEFAULT false;

-- Cards that wait for an answer now: the counter of their last message.
UPDATE card_execution_states s
   SET counter = ('x' || lpad(m.counter_hex, 16, '0'))::bit(64)::bigint
  FROM campaign_card_latest l, message_history m
 WHERE s.campaign_id = l.campaign_id AND s.card_id = l.card_id AND s.transition_seq = l.transition_seq
   AND l.status IN ('pending', 'queued', 'awaiting_dlr', 'awaiting_mo')
   AND m.id = l.last_msg_id AND m.counter_hex <> '';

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
