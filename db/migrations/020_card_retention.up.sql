-- 020: card results are kept for 13 months (397 days) unless an admin says
-- otherwise; 0 still keeps them for ever (docs/tuning.md, "How long results
-- are kept").
--
-- card_state_retention_from: nothing is deleted before then. After an upgrade
-- that sets the period, that is a week: time to look and to change it.
-- message_events_deleted_before: how far the engine has deleted messages.
ALTER TABLE engine_settings
    ALTER COLUMN card_state_retention_days SET DEFAULT 397,
    ADD COLUMN card_state_retention_from     TIMESTAMPTZ,
    ADD COLUMN message_events_deleted_before TIMESTAMPTZ;

-- When the card results of a campaign were deleted. Its totals stay.
ALTER TABLE campaigns ADD COLUMN card_results_deleted_at TIMESTAMPTZ;

-- What an earlier version has deleted already: a campaign from before the
-- oldest day left may miss messages, and has fewer cards than its totals count
-- if it has lost results.
UPDATE engine_settings SET message_events_deleted_before = d.before
FROM (SELECT COALESCE((SELECT min(range_start) FROM timescaledb_information.chunks WHERE hypertable_name = 'message_events'),
                      date_trunc('day', now(), 'UTC')) AS before) d
WHERE message_retention_days > 0
   OR EXISTS (SELECT 1 FROM audit_events WHERE action = 'settings.update' AND outcome = 'ok' AND summary ~ 'message retention .*→ [0-9]+ days');
UPDATE campaigns c SET card_results_deleted_at = now()
FROM campaign_stats s
WHERE s.campaign_id = c.id AND c.status NOT IN ('draft', 'scheduled', 'running', 'paused')
  AND COALESCE(c.started_at, c.created_at) < COALESCE(
      (SELECT min(range_start) FROM timescaledb_information.chunks WHERE hypertable_name = 'card_states'), 'infinity')
  AND s.total > (SELECT count(*) FROM campaign_cards(c.id, COALESCE(c.started_at, c.created_at) - INTERVAL '1 hour'));

-- 0 was the default. It stays where an admin has chosen it: the audit trail knows.
UPDATE engine_settings SET card_state_retention_days = 397,
    card_state_retention_from = CASE WHEN EXISTS (SELECT 1 FROM campaigns) THEN now() + INTERVAL '7 days' END
WHERE card_state_retention_days = 0
  AND NOT EXISTS (SELECT 1 FROM audit_events WHERE action = 'settings.update' AND outcome = 'ok'
                  AND summary ~ 'card state retention [0-9]+ days → keep');
